package update

import (
	"archive/zip"
	"bytes"
	"errors"
	"io"
	"path/filepath"
	"strings"
)

func extractZip(data []byte, dst io.Writer) error {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return err
	}
	found := false
	for _, f := range zr.File {
		// No archive path is ever used as a filesystem path.
		if f.Name != "ax.exe" {
			continue
		}
		if found || !f.Mode().IsRegular() || f.UncompressedSize64 < 1 || f.UncompressedSize64 > maxBinary {
			return errors.New("invalid ax.exe archive entry")
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		n, copyErr := io.Copy(dst, io.LimitReader(rc, maxBinary+1))
		closeErr := rc.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeErr != nil {
			return closeErr
		}
		if n < 1 || n > maxBinary {
			return errors.New("invalid or oversized ax.exe archive entry")
		}
		found = true
	}
	if !found {
		return errors.New("release archive did not contain ax.exe")
	}
	return nil
}

// windowsVersionsRoot checks whether exePath follows the official side-by-side
// Windows installer layout: <LOCALAPPDATA>\ax\versions\<version>\ax.exe.
// Uses pure string normalization so it can be verified on every OS.
func windowsVersionsRoot(exePath, localAppData string) (string, bool) {
	if exePath == "" || localAppData == "" {
		return "", false
	}
	normExe := normalizeWindowsPath(exePath)
	normRoot := normalizeWindowsPath(localAppData) + `\ax\versions`
	lowerExe := strings.ToLower(normExe)
	lowerPrefix := strings.ToLower(normRoot) + `\`
	if !strings.HasPrefix(lowerExe, lowerPrefix) {
		return "", false
	}
	rest := normExe[len(lowerPrefix):]
	ver, file, ok := strings.Cut(rest, `\`)
	if !ok || ver == "" || ver == "." || ver == ".." || strings.Contains(file, `\`) || !strings.EqualFold(file, "ax.exe") {
		return "", false
	}
	return normRoot, true
}

func normalizeWindowsPath(p string) string {
	p = strings.ReplaceAll(strings.TrimSpace(p), "/", `\`)
	for strings.Contains(p, `\\`) && !strings.HasPrefix(p, `\\`) {
		p = strings.ReplaceAll(p, `\\`, `\`)
	}
	if len(p) > 3 {
		p = strings.TrimRight(p, `\`)
	}
	return p
}

// rewriteWindowsPath puts firstDir at the front of a semicolon-delimited
// Windows PATH string while removing duplicate entries and older sibling
// entries under versionsRoot (matching install.ps1).
func rewriteWindowsPath(existing, firstDir, versionsRoot string) string {
	firstNorm := strings.ToLower(normalizeWindowsPath(firstDir))
	versionsPrefix := ""
	if versionsRoot != "" {
		versionsPrefix = strings.ToLower(normalizeWindowsPath(versionsRoot)) + `\`
	}
	out := []string{firstDir}
	for part := range strings.SplitSeq(existing, ";") {
		trimmed := strings.TrimSpace(part)
		if trimmed == "" {
			continue
		}
		norm := strings.ToLower(normalizeWindowsPath(trimmed))
		if norm == firstNorm {
			continue
		}
		if versionsPrefix != "" && strings.HasPrefix(norm, versionsPrefix) {
			continue
		}
		out = append(out, trimmed)
	}
	return strings.Join(out, ";")
}

func windowsForbiddenDir(exePath string, forbiddenRoots []string) bool {
	lower := strings.ToLower(normalizeWindowsPath(exePath))
	for _, marker := range []string{`\scoop\`, `\chocolatey\`, `\winget\`, `\mise\`, `\programdata\`} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	for _, root := range forbiddenRoots {
		r := strings.ToLower(normalizeWindowsPath(root))
		if r == "" {
			continue
		}
		if lower == r || strings.HasPrefix(lower, r+`\`) {
			return true
		}
	}
	return false
}

func windowsHoldPath(exePath, localAppData string) string {
	if versionsRoot, ok := windowsVersionsRoot(exePath, localAppData); ok {
		return filepath.Join(filepath.Dir(versionsRoot), "update-hold")
	}
	return exePath + ".update-hold"
}
