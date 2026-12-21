package backup

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
)

// s3Store implements Store over S3 and S3-compatible object storage (AWS S3,
// Cloudflare R2, Backblaze B2, GCS S3-interop, MinIO, Garage, RustFS) using
// lean stdlib AWS Signature V4 signing and HTTP Range requests for fast remote
// .axbak ZIP inspection without external SDK dependencies.
type s3Store struct {
	bucket    string
	prefix    string
	region    string
	endpoint  string
	pathStyle bool
	profile   string
	accessKey string
	secretKey string
	sessionTk string
	client    *http.Client
	nowFn     func() time.Time
}

func newS3Store(loc config.BackupLocation, u *url.URL) (*s3Store, error) {
	bucket := strings.TrimSpace(u.Host)
	if bucket == "" {
		return nil, fmt.Errorf("s3 URI %q missing bucket name", u.String())
	}
	prefix := strings.Trim(u.Path, "/")
	profile := cmp.Or(loc.Profile, strings.TrimSpace(os.Getenv("AWS_PROFILE")), "default")
	fileCreds := loadAWSSharedConfig(profile)

	region := cmp.Or(
		loc.Region,
		strings.TrimSpace(os.Getenv("AWS_REGION")),
		strings.TrimSpace(os.Getenv("AWS_DEFAULT_REGION")),
		fileCreds.region,
		"us-east-1",
	)
	endpoint := cmp.Or(
		loc.Endpoint,
		strings.TrimSpace(os.Getenv("AWS_ENDPOINT_URL_S3")),
		strings.TrimSpace(os.Getenv("AWS_ENDPOINT_URL")),
		fileCreds.endpoint,
	)
	accessKey := cmp.Or(strings.TrimSpace(os.Getenv("AWS_ACCESS_KEY_ID")), fileCreds.accessKey)
	secretKey := cmp.Or(strings.TrimSpace(os.Getenv("AWS_SECRET_ACCESS_KEY")), fileCreds.secretKey)
	sessionTk := cmp.Or(strings.TrimSpace(os.Getenv("AWS_SESSION_TOKEN")), fileCreds.sessionToken)

	pathStyle := loc.PathStyle
	if endpoint != "" && !loc.PathStyle {
		// Custom S3-compatible endpoints (MinIO, Garage, local tests) default to path-style.
		pathStyle = true
	}

	return &s3Store{
		bucket:    bucket,
		prefix:    prefix,
		region:    region,
		endpoint:  strings.TrimRight(endpoint, "/"),
		pathStyle: pathStyle,
		profile:   profile,
		accessKey: accessKey,
		secretKey: secretKey,
		sessionTk: sessionTk,
		client:    &http.Client{Timeout: 60 * time.Second},
		nowFn:     func() time.Time { return time.Now().UTC() },
	}, nil
}

func (s *s3Store) Location() string {
	if s.prefix == "" {
		return "s3://" + s.bucket
	}
	return "s3://" + s.bucket + "/" + s.prefix
}

func (s *s3Store) objectKey(name string) string {
	name = strings.TrimLeft(strings.ReplaceAll(name, "\\", "/"), "/")
	if s.prefix == "" {
		return name
	}
	if name == "" {
		return s.prefix
	}
	return s.prefix + "/" + name
}

func (s *s3Store) objectURL(key string, query url.Values) (string, string, error) {
	var base *url.URL
	var err error
	if s.endpoint != "" {
		base, err = url.Parse(s.endpoint)
		if err != nil {
			return "", "", fmt.Errorf("invalid s3 endpoint %q: %w", s.endpoint, err)
		}
	} else if s.pathStyle {
		base = &url.URL{Scheme: "https", Host: fmt.Sprintf("s3.%s.amazonaws.com", s.region)}
	} else {
		base = &url.URL{Scheme: "https", Host: fmt.Sprintf("%s.s3.%s.amazonaws.com", s.bucket, s.region)}
	}

	var rawPath string
	if s.pathStyle {
		rawPath = "/" + s3EncodePath(s.bucket)
		if key != "" {
			rawPath += "/" + s3EncodePath(key)
		}
	} else {
		rawPath = "/"
		if key != "" {
			rawPath += s3EncodePath(key)
		}
	}

	if base.Host == "" || (base.Scheme != "http" && base.Scheme != "https") || base.User != nil || base.RawQuery != "" || base.Fragment != "" {
		return "", "", fmt.Errorf("invalid S3 endpoint")
	}
	rawPath = strings.TrimRight(base.EscapedPath(), "/") + rawPath
	full := base.Scheme + "://" + base.Host + rawPath
	if len(query) > 0 {
		full += "?" + s3CanonicalQuery(query)
	}
	return full, rawPath, nil
}

func (s *s3Store) doSigned(ctx context.Context, method, key string, query url.Values, headers map[string]string, payload []byte) (*http.Response, error) {
	fullURL, canonURI, err := s.objectURL(key, query)
	if err != nil {
		return nil, err
	}
	var body io.Reader
	if len(payload) > 0 {
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, fullURL, body)
	if err != nil {
		return nil, err
	}
	if len(payload) > 0 {
		req.ContentLength = int64(len(payload))
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if err := s.signRequest(req, canonURI, query, payload); err != nil {
		return nil, err
	}
	return s.client.Do(req)
}

func (s *s3Store) signRequest(req *http.Request, canonURI string, query url.Values, payload []byte) error {
	now := s.nowFn().UTC()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")

	sum := sha256.Sum256(payload)
	payloadHash := hex.EncodeToString(sum[:])

	req.Header.Set("Host", req.URL.Host)
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	if s.sessionTk != "" {
		req.Header.Set("X-Amz-Security-Token", s.sessionTk)
	}

	// Allow anonymous/unsigned access to public buckets when no credentials are configured.
	if s.accessKey == "" || s.secretKey == "" {
		return nil
	}

	headerKeys := make([]string, 0, len(req.Header)+1)
	canonMap := map[string]string{"host": req.URL.Host}
	headerKeys = append(headerKeys, "host")
	for k, vals := range req.Header {
		lk := strings.ToLower(k)
		if lk == "host" || lk == "authorization" || lk == "user-agent" {
			continue
		}
		trimmed := make([]string, len(vals))
		for i, v := range vals {
			trimmed[i] = strings.Join(strings.Fields(strings.TrimSpace(v)), " ")
		}
		canonMap[lk] = strings.Join(trimmed, ",")
		headerKeys = append(headerKeys, lk)
	}
	slices.Sort(headerKeys)

	var canonHeaders strings.Builder
	for _, k := range headerKeys {
		canonHeaders.WriteString(k)
		canonHeaders.WriteByte(':')
		canonHeaders.WriteString(canonMap[k])
		canonHeaders.WriteByte('\n')
	}
	signedHeaders := strings.Join(headerKeys, ";")

	canonRequest := strings.Join([]string{
		req.Method,
		canonURI,
		s3CanonicalQuery(query),
		canonHeaders.String(),
		signedHeaders,
		payloadHash,
	}, "\n")

	crSum := sha256.Sum256([]byte(canonRequest))
	scope := fmt.Sprintf("%s/%s/s3/aws4_request", dateStamp, s.region)
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		scope,
		hex.EncodeToString(crSum[:]),
	}, "\n")

	kDate := hmacSHA256([]byte("AWS4"+s.secretKey), dateStamp)
	kRegion := hmacSHA256(kDate, s.region)
	kService := hmacSHA256(kRegion, "s3")
	kSigning := hmacSHA256(kService, "aws4_request")
	signature := hex.EncodeToString(hmacSHA256(kSigning, stringToSign))

	authHeader := fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		s.accessKey, scope, signedHeaders, signature)
	req.Header.Set("Authorization", authHeader)
	return nil
}

func hmacSHA256(key []byte, msg string) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(msg))
	return mac.Sum(nil)
}

func s3EncodeSegment(seg string) string {
	var b strings.Builder
	for i := range len(seg) {
		c := seg[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func s3EncodePath(p string) string {
	parts := strings.Split(p, "/")
	for i, seg := range parts {
		parts[i] = s3EncodeSegment(seg)
	}
	return strings.Join(parts, "/")
}

func s3CanonicalQuery(q url.Values) string {
	if len(q) == 0 {
		return ""
	}
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var pairs []string
	for _, k := range keys {
		vals := slices.Clone(q[k])
		slices.Sort(vals)
		ek := s3EncodeSegment(k)
		for _, v := range vals {
			pairs = append(pairs, ek+"="+s3EncodeSegment(v))
		}
	}
	return strings.Join(pairs, "&")
}

type s3ListResult struct {
	IsTruncated           bool   `xml:"IsTruncated"`
	NextContinuationToken string `xml:"NextContinuationToken"`
	Contents              []struct {
		Key          string    `xml:"Key"`
		Size         int64     `xml:"Size"`
		LastModified time.Time `xml:"LastModified"`
	} `xml:"Contents"`
}

func (s *s3Store) List(ctx context.Context) ([]ObjectInfo, error) {
	var out []ObjectInfo
	var token string
	seen := map[string]bool{}
	listPrefix := s.prefix
	if listPrefix != "" {
		listPrefix += "/"
	}

	for {
		q := url.Values{
			"list-type": {"2"},
		}
		if listPrefix != "" {
			q.Set("prefix", listPrefix)
		}
		if token != "" {
			q.Set("continuation-token", token)
		}
		resp, err := s.doSigned(ctx, http.MethodGet, "", q, nil, nil)
		if err != nil {
			return nil, fmt.Errorf("s3 list %s: %w", s.Location(), err)
		}
		raw, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}
		if resp.StatusCode >= 300 {
			return nil, fmt.Errorf("s3 list %s failed (%d): %s", s.Location(), resp.StatusCode, strings.TrimSpace(string(raw)))
		}
		var parsed s3ListResult
		if err := xml.Unmarshal(raw, &parsed); err != nil {
			return nil, fmt.Errorf("decode s3 list xml: %w", err)
		}
		for _, item := range parsed.Contents {
			if !strings.HasSuffix(strings.ToLower(item.Key), ArchiveExt) {
				continue
			}
			rel := strings.TrimPrefix(item.Key, listPrefix)
			out = append(out, ObjectInfo{
				Name:    rel,
				URI:     "s3://" + s.bucket + "/" + item.Key,
				Size:    item.Size,
				ModTime: item.LastModified.UTC(),
			})
		}
		if !parsed.IsTruncated {
			break
		}
		token = parsed.NextContinuationToken
		if token == "" || seen[token] {
			return nil, fmt.Errorf("truncated S3 listing without a new continuation token")
		}
		seen[token] = true
	}

	sortObjectsNewestFirst(out)
	return out, nil
}

func (s *s3Store) Stat(ctx context.Context, name string) (ObjectInfo, error) {
	key := s.objectKey(name)
	resp, err := s.doSigned(ctx, http.MethodHead, key, nil, nil, nil)
	if err != nil {
		return ObjectInfo{}, fmt.Errorf("s3 head %s: %w", key, err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode >= 300 {
		return ObjectInfo{}, fmt.Errorf("s3 head %s failed (%d)", key, resp.StatusCode)
	}
	size := resp.ContentLength
	if size < 0 {
		if cl := resp.Header.Get("Content-Length"); cl != "" {
			if n, err := strconv.ParseInt(cl, 10, 64); err == nil {
				size = n
			}
		}
	}
	if size < 0 {
		return ObjectInfo{}, fmt.Errorf("missing S3 content length for %s", key)
	}
	var mod time.Time
	if lm := resp.Header.Get("Last-Modified"); lm != "" {
		mod, _ = http.ParseTime(lm)
	}
	return ObjectInfo{
		Name:    name,
		URI:     "s3://" + s.bucket + "/" + key,
		Size:    size,
		ModTime: mod.UTC(),
	}, nil
}

func (s *s3Store) OpenReaderAt(ctx context.Context, name string) (ReaderAtCloser, int64, error) {
	info, err := s.Stat(ctx, name)
	if err != nil {
		return nil, 0, err
	}
	key := s.objectKey(name)
	ra := newRangeBlockReader(info.Size, 64<<10, func(start, end int64) ([]byte, error) {
		hdr := map[string]string{
			"Range": fmt.Sprintf("bytes=%d-%d", start, end),
		}
		resp, err := s.doSigned(ctx, http.MethodGet, key, nil, hdr, nil)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		expected := fmt.Sprintf("bytes %d-%d/%d", start, end, info.Size)
		if resp.StatusCode != http.StatusPartialContent || resp.Header.Get("Content-Range") != expected {
			return nil, fmt.Errorf("S3 range %s: expected 206 %s, got %d %q", key, expected, resp.StatusCode, resp.Header.Get("Content-Range"))
		}
		want := end - start + 1
		raw, err := io.ReadAll(io.LimitReader(resp.Body, want+1))
		if err != nil {
			return nil, err
		}
		if int64(len(raw)) != want {
			return nil, fmt.Errorf("S3 range %s: expected %d bytes, got %d", key, want, len(raw))
		}
		return raw, nil
	}, nil)
	return ra, info.Size, nil
}

func (s *s3Store) Put(ctx context.Context, name string, r io.Reader) (int64, error) {
	payload, err := io.ReadAll(r)
	if err != nil {
		return 0, err
	}
	key := s.objectKey(name)
	resp, err := s.doSigned(ctx, http.MethodPut, key, nil, map[string]string{
		"Content-Type": "application/zip",
	}, payload)
	if err != nil {
		return 0, fmt.Errorf("s3 put %s: %w", key, err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode >= 300 {
		return 0, fmt.Errorf("s3 put %s failed (%d): %s", key, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return int64(len(payload)), nil
}

type awsSharedCreds struct {
	accessKey    string
	secretKey    string
	sessionToken string
	region       string
	endpoint     string
}

func loadAWSSharedConfig(profile string) awsSharedCreds {
	var out awsSharedCreds
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return out
	}
	credPath := cmp.Or(os.Getenv("AWS_SHARED_CREDENTIALS_FILE"), filepath.Join(home, ".aws", "credentials"))
	if kv := readINISection(credPath, profile); len(kv) > 0 {
		out.accessKey = kv["aws_access_key_id"]
		out.secretKey = kv["aws_secret_access_key"]
		out.sessionToken = kv["aws_session_token"]
	}
	cfgPath := cmp.Or(os.Getenv("AWS_CONFIG_FILE"), filepath.Join(home, ".aws", "config"))
	cfgSec := profile
	if profile != "default" {
		cfgSec = "profile " + profile
	}
	if kv := readINISection(cfgPath, cfgSec); len(kv) > 0 {
		out.region = kv["region"]
		out.endpoint = kv["endpoint_url"]
	}
	return out
}

func readINISection(path, section string) map[string]string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	out := map[string]string{}
	inSec := false
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			sec := strings.TrimSpace(line[1 : len(line)-1])
			inSec = sec == section
			continue
		}
		if !inSec {
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok {
			out[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
		}
	}
	return out
}
