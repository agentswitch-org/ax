package backup

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os/exec"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"
)

// SFTP v3 protocol constants (draft-ietf-secsh-filexfer-02).
const (
	sftpInit    byte = 1
	sftpVersion byte = 2
	sftpOpen    byte = 3
	sftpClose   byte = 4
	sftpRead    byte = 5
	sftpWrite   byte = 6
	sftpOpendir byte = 11
	sftpReaddir byte = 12
	sftpRemove  byte = 13
	sftpMkdir   byte = 14
	sftpStat    byte = 17
	sftpRename  byte = 18
	sftpStatus  byte = 101
	sftpHandle  byte = 102
	sftpData    byte = 103
	sftpName    byte = 104
	sftpAttrs   byte = 105

	sftpFlagRead   uint32 = 0x00000001
	sftpFlagWrite  uint32 = 0x00000002
	sftpFlagCreate uint32 = 0x00000008
	sftpFlagTrunc  uint32 = 0x00000010

	sftpAttrSize        uint32 = 0x00000001
	sftpAttrUIDGID      uint32 = 0x00000002
	sftpAttrPermissions uint32 = 0x00000004
	sftpAttrACModTime   uint32 = 0x00000008
	sftpAttrExtended    uint32 = 0x80000000

	sftpFXOK          uint32 = 0
	sftpFXEOF         uint32 = 1
	sftpFXNoSuchFile  uint32 = 2
	sftpMaxPacketSize uint32 = 32 << 20
)

type sftpTransport interface {
	io.Reader
	io.Writer
	io.Closer
}

// sftpStore implements Store over SFTP v3 piped directly through `ssh -s sftp`
// so users automatically inherit ~/.ssh/config, ProxyJump, ssh-agent, and keys
// while getting zero-shell-injection random-access SSH_FXP_READ for .axbak ZIPs.
type sftpStore struct {
	location, host, user, port, dir string
	dial                            func(ctx context.Context) (sftpTransport, error)
}

func newSFTPStore(u *url.URL) (*sftpStore, error) {
	host := strings.TrimSpace(u.Hostname())
	if host == "" {
		return nil, fmt.Errorf("sftp URI %q missing host", u.String())
	}
	if strings.HasPrefix(host, "-") || strings.ContainsAny(host, " \t\r\n") {
		return nil, fmt.Errorf("invalid sftp host %q", host)
	}
	var user string
	if u.User != nil {
		user = strings.TrimSpace(u.User.Username())
		if strings.HasPrefix(user, "-") || strings.ContainsAny(user, " \t\r\n") {
			return nil, fmt.Errorf("invalid sftp user %q", user)
		}
	}
	port := strings.TrimSpace(u.Port())
	if port != "" {
		if p, err := strconv.Atoi(port); err != nil || p <= 0 || p > 65535 {
			return nil, fmt.Errorf("invalid sftp port %q", port)
		}
	}
	st := &sftpStore{location: u.String(), host: host, user: user, port: port, dir: path.Clean(u.Path)}
	st.dial = st.dialSSH
	return st, nil
}

func newSFTPStoreWithDialer(location, dir string, dial func(ctx context.Context) (sftpTransport, error)) *sftpStore {
	return &sftpStore{location: location, dir: path.Clean(dir), dial: dial}
}

type sshSubprocTransport struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser
}

func (t *sshSubprocTransport) Read(p []byte) (int, error)  { return t.stdout.Read(p) }
func (t *sshSubprocTransport) Write(p []byte) (int, error) { return t.stdin.Write(p) }
func (t *sshSubprocTransport) Close() error {
	_ = t.stdin.Close()
	_ = t.stdout.Close()
	return t.cmd.Wait()
}

func (s *sftpStore) sshArgs() []string {
	args := []string{"-o", "BatchMode=yes", "-o", "ClearAllForwardings=yes"}
	if s.port != "" {
		args = append(args, "-p", s.port)
	}
	dest := s.host
	if s.user != "" {
		dest = s.user + "@" + s.host
	}
	return append(args, "-s", "--", dest, "sftp")
}

func (s *sftpStore) dialSSH(ctx context.Context) (sftpTransport, error) {
	cmd := exec.CommandContext(ctx, "ssh", s.sshArgs()...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start ssh sftp subsystem: %w", err)
	}
	return &sshSubprocTransport{cmd: cmd, stdin: stdin, stdout: stdout}, nil
}

func (s *sftpStore) Location() string { return s.location }

func (s *sftpStore) remotePath(name string) (string, error) {
	cleaned := path.Clean(strings.TrimLeft(strings.ReplaceAll(name, "\\", "/"), "/"))
	if cleaned == "" || cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.ContainsRune(cleaned, '\x00') {
		return "", fmt.Errorf("invalid sftp object name %q", name)
	}
	if s.dir == "" || s.dir == "." {
		return cleaned, nil
	}
	return path.Join(s.dir, cleaned), nil
}

func (s *sftpStore) openClient(ctx context.Context) (*sftpClient, error) {
	tr, err := s.dial(ctx)
	if err != nil {
		return nil, err
	}
	c := &sftpClient{tr: tr}
	if err := c.handshake(); err != nil {
		_ = tr.Close()
		return nil, err
	}
	return c, nil
}

func (s *sftpStore) List(ctx context.Context) ([]ObjectInfo, error) {
	c, err := s.openClient(ctx)
	if err != nil {
		return nil, err
	}
	defer c.Close()

	entries, err := c.readDir(s.dir)
	if err != nil {
		if errors.Is(err, errSFTPNoSuchFile) {
			return nil, nil
		}
		return nil, err
	}
	baseURI := strings.TrimRight(s.location, "/") + "/"
	var out []ObjectInfo
	add := func(rel string, e sftpEntry) {
		if !e.isDir && strings.HasSuffix(strings.ToLower(e.name), ArchiveExt) {
			out = append(out, ObjectInfo{Name: rel, URI: baseURI + rel, Size: e.size, ModTime: e.modTime})
		}
	}
	for _, e := range entries {
		if e.name == "." || e.name == ".." {
			continue
		}
		if e.isDir {
			sub, err := c.readDir(s.dir + "/" + e.name)
			if err != nil {
				if errors.Is(err, errSFTPNoSuchFile) {
					continue
				}
				return nil, err
			}
			for _, se := range sub {
				add(e.name+"/"+se.name, se)
			}
			continue
		}
		add(e.name, e)
	}
	sortObjectsNewestFirst(out)
	return out, nil
}

func (s *sftpStore) Stat(ctx context.Context, name string) (ObjectInfo, error) {
	c, err := s.openClient(ctx)
	if err != nil {
		return ObjectInfo{}, err
	}
	defer c.Close()
	rp, err := s.remotePath(name)
	if err != nil {
		return ObjectInfo{}, err
	}
	attrs, err := c.stat(rp)
	if err != nil {
		return ObjectInfo{}, err
	}
	return ObjectInfo{Name: name, URI: strings.TrimRight(s.location, "/") + "/" + name, Size: attrs.size, ModTime: attrs.modTime}, nil
}

func (s *sftpStore) OpenReaderAt(ctx context.Context, name string) (ReaderAtCloser, int64, error) {
	c, err := s.openClient(ctx)
	if err != nil {
		return nil, 0, err
	}
	ok := false
	defer func() {
		if !ok {
			_ = c.Close()
		}
	}()
	rp, err := s.remotePath(name)
	if err != nil {
		return nil, 0, err
	}
	attrs, err := c.stat(rp)
	if err != nil {
		return nil, 0, err
	}
	handle, err := c.open(rp, sftpFlagRead)
	if err != nil {
		return nil, 0, err
	}
	ok = true
	var mu sync.Mutex
	ra := newRangeBlockReader(attrs.size, 64<<10, func(start, end int64) ([]byte, error) {
		mu.Lock()
		defer mu.Unlock()
		return c.readRange(handle, start, end-start+1)
	}, func() error {
		mu.Lock()
		defer mu.Unlock()
		return errors.Join(c.closeHandle(handle), c.Close())
	})
	return ra, attrs.size, nil
}

func (s *sftpStore) Put(ctx context.Context, name string, r io.Reader) (int64, error) {
	c, err := s.openClient(ctx)
	if err != nil {
		return 0, err
	}
	defer c.Close()
	rp, err := s.remotePath(name)
	if err != nil {
		return 0, err
	}
	if err := c.mkdirAll(path.Dir(rp)); err != nil {
		return 0, err
	}
	tmpPath := path.Join(path.Dir(rp), ".axbak-tmp-"+NewBackupID())
	handle, err := c.open(tmpPath, sftpFlagWrite|sftpFlagCreate|sftpFlagTrunc)
	if err != nil {
		return 0, fmt.Errorf("sftp open %s: %w", tmpPath, err)
	}
	handleOpen, cleanupTmp := true, true
	defer func() {
		if handleOpen {
			_ = c.closeHandle(handle)
		}
		if cleanupTmp {
			_ = c.remove(tmpPath)
		}
	}()
	buf := make([]byte, 32<<10)
	var offset uint64
	for {
		n, readErr := r.Read(buf)
		if n > 0 {
			if err := c.write(handle, offset, buf[:n]); err != nil {
				return int64(offset), err
			}
			offset += uint64(n)
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return int64(offset), readErr
		}
	}
	handleOpen = false
	if err := c.closeHandle(handle); err != nil {
		return int64(offset), err
	}
	if err := c.rename(tmpPath, rp); err != nil {
		return int64(offset), fmt.Errorf("sftp rename %s -> %s: %w", tmpPath, rp, err)
	}
	cleanupTmp = false
	return int64(offset), nil
}

// --- Lean SFTP v3 binary wire client ---

var errSFTPNoSuchFile = errors.New("sftp: no such file")

type sftpClient struct {
	tr     sftpTransport
	nextID uint32
}

type sftpEntry struct {
	name    string
	size    int64
	modTime time.Time
	isDir   bool
}

func (c *sftpClient) Close() error { return c.tr.Close() }

func (c *sftpClient) id() uint32 {
	c.nextID++
	return c.nextID
}

func (c *sftpClient) sendPacket(pktType byte, payload []byte) error {
	var hdr [5]byte
	binary.BigEndian.PutUint32(hdr[0:4], uint32(1+len(payload)))
	hdr[4] = pktType
	if _, err := c.tr.Write(hdr[:]); err != nil {
		return err
	}
	if len(payload) > 0 {
		_, err := c.tr.Write(payload)
		return err
	}
	return nil
}

func (c *sftpClient) recvPacket() (byte, []byte, error) {
	var lenBuf [4]byte
	if _, err := io.ReadFull(c.tr, lenBuf[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(lenBuf[:])
	if n == 0 || n > sftpMaxPacketSize {
		return 0, nil, fmt.Errorf("invalid sftp packet length %d", n)
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(c.tr, body); err != nil {
		return 0, nil, err
	}
	if c.nextID != 0 && (len(body) < 5 || binary.BigEndian.Uint32(body[1:5]) != c.nextID) {
		return 0, nil, fmt.Errorf("SFTP response does not match request %d", c.nextID)
	}
	return body[0], body[1:], nil
}

func (c *sftpClient) call(pktType byte, payload []byte) (byte, []byte, error) {
	buf := append(appendU32(make([]byte, 0, 4+len(payload)), c.id()), payload...)
	if err := c.sendPacket(pktType, buf); err != nil {
		return 0, nil, err
	}
	return c.recvPacket()
}

func (c *sftpClient) callStatus(pktType byte, op string, payload []byte) error {
	typ, body, err := c.call(pktType, payload)
	if err != nil {
		return err
	}
	if typ != sftpStatus {
		if op != "" {
			return fmt.Errorf("sftp %s: unexpected packet %d", op, typ)
		}
		return fmt.Errorf("expected SFTP status, got %d", typ)
	}
	return sftpStatusErr(body)
}

func (c *sftpClient) callPayload(pktType, wantType byte, op string, payload []byte, eofErr error) ([]byte, error) {
	typ, body, err := c.call(pktType, payload)
	if err != nil {
		// A dropped transport is a truncated response, even between packets.
		// Only a decoded SSH_FX_EOF may signal a completed listing.
		if errors.Is(err, io.EOF) {
			return nil, io.ErrUnexpectedEOF
		}
		return nil, err
	}
	if typ == sftpStatus {
		if eofErr != nil {
			code, msg, err := parseSFTPStatus(body)
			if err != nil {
				return nil, err
			}
			if code == sftpFXEOF {
				return nil, eofErr
			}
			return nil, fmt.Errorf("sftp %s status %d: %s", op, code, msg)
		}
		return nil, sftpStatusErr(body)
	}
	if typ != wantType {
		return nil, fmt.Errorf("sftp %s: unexpected packet %d", op, typ)
	}
	_, rest, err := readU32(body)
	return rest, err
}

func (c *sftpClient) openHandle(pktType byte, op string, payload []byte) (string, error) {
	rest, err := c.callPayload(pktType, sftpHandle, op, payload, nil)
	if err != nil {
		return "", err
	}
	h, _, err := readStr(rest)
	return h, err
}

func (c *sftpClient) handshake() error {
	var p [4]byte
	binary.BigEndian.PutUint32(p[:], 3)
	if err := c.sendPacket(sftpInit, p[:]); err != nil {
		return fmt.Errorf("sftp init: %w", err)
	}
	typ, body, err := c.recvPacket()
	if err != nil {
		return fmt.Errorf("sftp version: %w", err)
	}
	if typ != sftpVersion || len(body) < 4 {
		return fmt.Errorf("unexpected sftp handshake response type %d", typ)
	}
	if version := binary.BigEndian.Uint32(body); version != 3 {
		return fmt.Errorf("unsupported SFTP version %d, require v3", version)
	}
	return nil
}

func appendU32(b []byte, v uint32) []byte { return binary.BigEndian.AppendUint32(b, v) }
func appendU64(b []byte, v uint64) []byte { return binary.BigEndian.AppendUint64(b, v) }
func appendStr(b []byte, s string) []byte { return append(appendU32(b, uint32(len(s))), s...) }
func appendBytes(b, data []byte) []byte   { return append(appendU32(b, uint32(len(data))), data...) }

func readU32(b []byte) (uint32, []byte, error) {
	if len(b) < 4 {
		return 0, nil, io.ErrUnexpectedEOF
	}
	return binary.BigEndian.Uint32(b[:4]), b[4:], nil
}

func readStr(b []byte) (string, []byte, error) {
	n, rest, err := readU32(b)
	if err != nil {
		return "", nil, err
	}
	if uint32(len(rest)) < n {
		return "", nil, io.ErrUnexpectedEOF
	}
	return string(rest[:n]), rest[n:], nil
}

func takeBytes(b []byte, n int) ([]byte, []byte, error) {
	if len(b) < n {
		return nil, nil, io.ErrUnexpectedEOF
	}
	return b[:n], b[n:], nil
}

func parseSFTPStatus(body []byte) (uint32, string, error) {
	_, rest, err := readU32(body)
	if err != nil {
		return 0, "", err
	}
	code, rest, err := readU32(rest)
	if err != nil {
		return 0, "", err
	}
	msg, _, _ := readStr(rest)
	return code, msg, nil
}

func sftpStatusErr(body []byte) error {
	code, msg, err := parseSFTPStatus(body)
	if err != nil {
		return err
	}
	if code == sftpFXOK {
		return nil
	}
	if code == sftpFXNoSuchFile {
		return fmt.Errorf("%w: %s", errSFTPNoSuchFile, msg)
	}
	return fmt.Errorf("sftp status %d: %s", code, msg)
}

func parseSFTPAttrs(b []byte) (sftpEntry, []byte, error) {
	flags, rest, err := readU32(b)
	if err != nil {
		return sftpEntry{}, nil, err
	}
	var e sftpEntry
	var raw []byte
	if flags&sftpAttrSize != 0 {
		if raw, rest, err = takeBytes(rest, 8); err != nil {
			return e, nil, err
		}
		e.size = int64(binary.BigEndian.Uint64(raw))
	}
	if flags&sftpAttrUIDGID != 0 {
		if _, rest, err = takeBytes(rest, 8); err != nil {
			return e, nil, err
		}
	}
	if flags&sftpAttrPermissions != 0 {
		var perm uint32
		if perm, rest, err = readU32(rest); err != nil {
			return e, nil, err
		}
		e.isDir = (perm & 0o170000) == 0o040000
	}
	if flags&sftpAttrACModTime != 0 {
		if raw, rest, err = takeBytes(rest, 8); err != nil {
			return e, nil, err
		}
		e.modTime = time.Unix(int64(binary.BigEndian.Uint32(raw[4:8])), 0).UTC()
	}
	if flags&sftpAttrExtended != 0 {
		var count uint32
		if count, rest, err = readU32(rest); err != nil {
			return e, nil, err
		}
		for range count {
			if _, rest, err = readStr(rest); err != nil {
				return e, nil, err
			}
			if _, rest, err = readStr(rest); err != nil {
				return e, nil, err
			}
		}
	}
	return e, rest, nil
}

func (c *sftpClient) open(p string, pflags uint32) (string, error) {
	return c.openHandle(sftpOpen, "open", appendU32(appendU32(appendStr(nil, p), pflags), 0))
}

func (c *sftpClient) closeHandle(h string) error {
	return c.callStatus(sftpClose, "", appendStr(nil, h))
}

func (c *sftpClient) stat(p string) (sftpEntry, error) {
	rest, err := c.callPayload(sftpStat, sftpAttrs, "stat", appendStr(nil, p), nil)
	if err != nil {
		return sftpEntry{}, err
	}
	e, _, err := parseSFTPAttrs(rest)
	return e, err
}

func (c *sftpClient) readDir(dir string) ([]sftpEntry, error) {
	handle, err := c.openHandle(sftpOpendir, "opendir", appendStr(nil, dir))
	if err != nil {
		return nil, err
	}
	defer c.closeHandle(handle)

	var out []sftpEntry
	for {
		rest, err := c.callPayload(sftpReaddir, sftpName, "readdir", appendStr(nil, handle), io.EOF)
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		count, rest, err := readU32(rest)
		if err != nil {
			return nil, err
		}
		for range count {
			var name string
			if name, rest, err = readStr(rest); err != nil {
				return nil, err
			}
			if _, rest, err = readStr(rest); err != nil { // longname
				return nil, err
			}
			var e sftpEntry
			if e, rest, err = parseSFTPAttrs(rest); err != nil {
				return nil, err
			}
			e.name = name
			out = append(out, e)
		}
	}
}

func (c *sftpClient) readRange(handle string, offset, length int64) ([]byte, error) {
	out := make([]byte, 0, length)
	for cur, rem := offset, length; rem > 0; {
		chunk := min(rem, int64(32<<10))
		rest, err := c.callPayload(sftpRead, sftpData, "read", appendU32(appendU64(appendStr(nil, handle), uint64(cur)), uint32(chunk)), io.ErrUnexpectedEOF)
		if err != nil {
			return nil, err
		}
		n, rest, err := readU32(rest)
		if err != nil {
			return nil, err
		}
		if n == 0 || int64(n) > chunk || uint32(len(rest)) != n {
			return nil, io.ErrUnexpectedEOF
		}
		out = append(out, rest[:n]...)
		cur += int64(n)
		rem -= int64(n)
	}
	return out, nil
}

func (c *sftpClient) write(handle string, offset uint64, data []byte) error {
	return c.callStatus(sftpWrite, "write", appendBytes(appendU64(appendStr(nil, handle), offset), data))
}

func (c *sftpClient) mkdirAll(dir string) error {
	if dir == "" || dir == "." || dir == "/" {
		return nil
	}
	cur := ""
	if strings.HasPrefix(dir, "/") {
		cur = "/"
	}
	for _, p := range strings.Split(dir, "/") {
		if p == "" {
			continue
		}
		if cur == "" || cur == "/" {
			cur += p
		} else {
			cur += "/" + p
		}
		if err := c.callStatus(sftpMkdir, "mkdir", appendU32(appendStr(nil, cur), 0)); err != nil {
			if attr, statErr := c.stat(cur); statErr != nil || !attr.isDir {
				return err
			}
		}
	}
	return nil
}

func (c *sftpClient) remove(p string) error {
	return c.callStatus(sftpRemove, "", appendStr(nil, p))
}

func (c *sftpClient) rename(oldPath, newPath string) error {
	return c.callStatus(sftpRename, "", appendStr(appendStr(nil, oldPath), newPath))
}
