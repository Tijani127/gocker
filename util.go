package gocker

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Version is the gocker release version.
const Version = "0.2.0"

// Root returns gocker's data directory. GOCKER_ROOT wins, then
// %LOCALAPPDATA%\gocker, then %USERPROFILE%\.gocker.
func Root() (string, error) {
	if v := os.Getenv("GOCKER_ROOT"); v != "" {
		return v, nil
	}
	if v := os.Getenv("LOCALAPPDATA"); v != "" {
		return filepath.Join(v, "gocker"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("cannot determine home directory: %w", err)
	}
	return filepath.Join(home, ".gocker"), nil
}

func newID(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func shortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// HumanSize formats a byte count for display.
func HumanSize(n int64) string { return humanSize(n) }

// Ago formats a timestamp as a relative time.
func Ago(t time.Time) string { return ago(t) }

// ShortDigest truncates a digest for display.
func ShortDigest(d string) string { return shortDigest(d) }

// ShortID truncates a container or image ID for display.
func ShortID(id string) string { return shortID(id) }

func shortDigest(d string) string {
	if _, h, ok := strings.Cut(d, ":"); ok && len(h) > 12 {
		return h[:12]
	}
	return d
}

func humanSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func ago(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds ago", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
}

// parseSize parses "512m", "1g", "1024", "64mi" into bytes.
func parseSize(s string) (int64, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return 0, nil
	}
	s = strings.TrimSuffix(s, "ib")
	s = strings.TrimSuffix(s, "b")

	mult := int64(1)
	if len(s) > 0 {
		switch s[len(s)-1] {
		case 'k':
			mult, s = 1<<10, s[:len(s)-1]
		case 'm':
			mult, s = 1<<20, s[:len(s)-1]
		case 'g':
			mult, s = 1<<30, s[:len(s)-1]
		case 't':
			mult, s = 1<<40, s[:len(s)-1]
		}
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid size %q", s)
	}
	return int64(f * float64(mult)), nil
}

// longPath adds the Windows extended-length prefix when a path could exceed
// MAX_PATH. It is a no-op for relative paths and for paths already prefixed.
func longPath(p string) string {
	if len(p) < 240 || strings.HasPrefix(p, `\\?\`) {
		return p
	}
	if !filepath.IsAbs(p) {
		abs, err := filepath.Abs(p)
		if err != nil {
			return p
		}
		p = abs
	}
	if strings.HasPrefix(p, `\\`) {
		return `\\?\UNC\` + strings.TrimPrefix(p, `\\`)
	}
	return `\\?\` + p
}

// clearReadOnly makes a file or directory writable so it can be replaced or
// deleted. Windows layer entries often arrive with the read-only attribute.
func clearReadOnly(p string) {
	_ = os.Chmod(p, 0o666)
}

func dirExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

// moveDir renames src to dst. Windows sometimes refuses a directory move with
// "Access is denied" while a scanner or indexer holds the tree open, so the
// move is retried and finally falls back to copying.
func moveDir(src, dst string) error {
	var err error
	for i := 0; i < 5; i++ {
		if err = os.Rename(src, dst); err == nil {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	if cerr := copyTree(src, dst); cerr != nil {
		return fmt.Errorf("move %s to %s: %w (copy fallback: %v)", src, dst, err, cerr)
	}
	return nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(longPath(src))
	if err != nil {
		return err
	}
	defer in.Close()
	fi, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(longPath(dst), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, fi.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// copyTree copies a directory tree. Symlinks are recreated when the platform
// allows it; otherwise the link target's content is copied so the tree stays
// usable without administrator rights.
func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)

		info, err := d.Info()
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			link, err := os.Readlink(p)
			if err != nil {
				return err
			}
			_ = os.Remove(target)
			if err := os.Symlink(link, target); err == nil {
				return nil
			}
			return copyLinkTarget(p, link, target)
		}
		if info.Mode().IsRegular() {
			return copyFile(p, target)
		}
		return nil
	})
}

// copyLinkTarget copies the content a symlink points at, used when Windows
// refuses to create the link itself.
func copyLinkTarget(linkPath, link, target string) error {
	resolved := link
	if !filepath.IsAbs(resolved) {
		resolved = filepath.Join(filepath.Dir(linkPath), link)
	}
	fi, err := os.Stat(resolved)
	if err != nil {
		return nil // dangling link: nothing to copy
	}
	if fi.IsDir() {
		return copyTree(resolved, target)
	}
	return copyFile(resolved, target)
}
