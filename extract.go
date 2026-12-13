package gocker

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// applyLayer extracts one image layer on top of dest, honoring whiteouts
// (.wh.<name> deletes, .wh..wh..opq empties a directory).
func applyLayer(blob, dest string, warn *warnOnce) error {
	f, err := os.Open(blob)
	if err != nil {
		return err
	}
	defer f.Close()

	br := bufio.NewReader(f)
	magic, _ := br.Peek(4)
	if len(magic) >= 4 && magic[0] == 0x28 && magic[1] == 0xb5 && magic[2] == 0x2f && magic[3] == 0xfd {
		return fmt.Errorf("zstd-compressed layers are not supported")
	}
	var r io.Reader = br
	if len(magic) >= 2 && magic[0] == 0x1f && magic[1] == 0x8b {
		zr, err := gzip.NewReader(br)
		if err != nil {
			return err
		}
		defer zr.Close()
		r = zr
	}

	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if err := applyEntry(dest, hdr, tr, warn); err != nil {
			return fmt.Errorf("%s: %w", hdr.Name, err)
		}
	}
}

func applyEntry(dest string, hdr *tar.Header, r io.Reader, warn *warnOnce) error {
	name := filepath.ToSlash(hdr.Name)
	base := path.Base(name)
	dir := path.Dir(name)

	switch {
	case base == ".wh..wh..opq":
		target, err := targetPath(dest, dir)
		if err != nil {
			return err
		}
		entries, err := os.ReadDir(target)
		if err != nil {
			return nil // directory doesn't exist yet, nothing to hide
		}
		for _, e := range entries {
			if err := removeAllForce(filepath.Join(target, e.Name())); err != nil {
				return err
			}
		}
		return nil
	case strings.HasPrefix(base, ".wh."):
		if strings.HasPrefix(base, ".wh..wh.") {
			return nil // aufs bookkeeping entries
		}
		target, err := targetPath(dest, path.Join(dir, strings.TrimPrefix(base, ".wh.")))
		if err != nil {
			return err
		}
		return removeAllForce(target)
	}

	target, err := targetPath(dest, name)
	if err != nil {
		return err
	}

	switch hdr.Typeflag {
	case tar.TypeDir:
		if err := os.MkdirAll(longPath(target), 0o755); err != nil {
			return err
		}
		return nil

	case tar.TypeReg:
		if err := os.MkdirAll(longPath(filepath.Dir(target)), 0o755); err != nil {
			return err
		}
		if err := removeAllForce(target); err != nil {
			return err
		}
		f, err := os.OpenFile(longPath(target), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, fileMode(hdr.Mode))
		if err != nil {
			return err
		}
		if _, err := io.Copy(f, r); err != nil {
			f.Close()
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
		_ = os.Chtimes(target, hdr.ModTime, hdr.ModTime)
		_ = os.Chmod(target, fileMode(hdr.Mode))
		return nil

	case tar.TypeSymlink:
		if err := os.MkdirAll(longPath(filepath.Dir(target)), 0o755); err != nil {
			return err
		}
		if err := removeAllForce(target); err != nil {
			return err
		}
		if err := os.Symlink(hdr.Linkname, target); err == nil {
			return nil
		}
		// Windows without Developer Mode/seCreateSymbolicLink refuses to make
		// links. Copy the content it points at so the image stays usable.
		if err := copyLinkTarget(layerLinkAnchor(dest, target), rewriteLink(dest, hdr.Linkname), target); err == nil {
			return nil
		}
		warn.warnf("symlinks are not supported here; skipping %q (link to %q)", name, hdr.Linkname)
		return nil

	case tar.TypeLink:
		src, err := targetPath(dest, hdr.Linkname)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(longPath(filepath.Dir(target)), 0o755); err != nil {
			return err
		}
		if err := removeAllForce(target); err != nil {
			return err
		}
		if err := os.Link(src, target); err == nil {
			return nil
		}
		if err := copyFile(src, target); err == nil {
			return nil
		}
		warn.warnf("hard links are not supported here; skipping %q", name)
		return nil

	case tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
		warn.warnf("device nodes and FIFOs are skipped on Windows (first: %q)", name)
		return nil

	default:
		return nil
	}
}

// fileMode maps a POSIX mode onto what Windows can represent: read-only or
// writable. Executable bits do not exist here.
func fileMode(mode int64) os.FileMode {
	if mode&0o222 == 0 {
		return 0o444
	}
	return 0o644
}

// layerLinkAnchor is the stand-in for a symlink's location when the real link
// cannot be created: relative targets resolve from its parent directory.
func layerLinkAnchor(dest, target string) string {
	rel, err := filepath.Rel(dest, target)
	if err != nil {
		return target
	}
	return filepath.Join(dest, filepath.Dir(rel), "link")
}

// rewriteLink maps an absolute container path onto its layer equivalent so
// the fallback copy can find the file the link pointed at.
func rewriteLink(dest, link string) string {
	if filepath.IsAbs(link) || strings.HasPrefix(link, "/") {
		return filepath.Join(dest, filepath.FromSlash(strings.TrimPrefix(filepath.ToSlash(link), "/")))
	}
	return link
}

// collectExecPaths scans one layer and records the paths whose mode carries an
// executable bit. Windows filesystems do not store that bit, so gocker keeps
// the list beside the image and replays it when it rebuilds a layer tar for
// the engine. Symlinks are flattened to a copy of their target when Windows
// refuses to create the link, so they are marked executable too.
func collectExecPaths(blob string, set map[string]bool) error {
	f, err := os.Open(blob)
	if err != nil {
		return err
	}
	defer f.Close()

	br := bufio.NewReader(f)
	magic, _ := br.Peek(4)
	if len(magic) >= 4 && magic[0] == 0x28 && magic[1] == 0xb5 && magic[2] == 0x2f && magic[3] == 0xfd {
		return fmt.Errorf("zstd-compressed layers are not supported")
	}
	var r io.Reader = br
	if len(magic) >= 2 && magic[0] == 0x1f && magic[1] == 0x8b {
		zr, err := gzip.NewReader(br)
		if err != nil {
			return err
		}
		defer zr.Close()
		r = zr
	}

	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		name := path.Clean("/" + filepath.ToSlash(hdr.Name))[1:]
		if name == "" || name == "/" {
			continue
		}
		base := path.Base(name)
		dir := path.Dir(name)

		if base == ".wh..wh..opq" {
			dropPrefix(set, dir)
			continue
		}
		if strings.HasPrefix(base, ".wh.") && !strings.HasPrefix(base, ".wh..wh.") {
			dropPrefix(set, path.Join(dir, strings.TrimPrefix(base, ".wh.")))
			continue
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			// Directories are always written as 0755.
		case tar.TypeSymlink, tar.TypeLink:
			set[name] = true
		case tar.TypeReg:
			if hdr.Mode&0o111 != 0 {
				set[name] = true
			} else {
				delete(set, name)
			}
		}
	}
}

func dropPrefix(set map[string]bool, prefix string) {
	prefix = path.Clean(prefix)
	prefix = strings.TrimPrefix(prefix, "/")
	for k := range set {
		if k == prefix || strings.HasPrefix(k, prefix+"/") {
			delete(set, k)
		}
	}
}

// readExecList reads a stored executable-path list. A missing file is not an
// error: it just means nothing is known to be executable.
func readExecList(p string) map[string]bool {
	out := map[string]bool{}
	raw, err := os.ReadFile(p)
	if err != nil {
		return out
	}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			out[line] = true
		}
	}
	return out
}

// writeExecList stores the executable-path list for an image.
func writeExecList(p string, set map[string]bool) error {
	if len(set) == 0 {
		return os.WriteFile(p, nil, 0o644)
	}
	paths := make([]string, 0, len(set))
	for k := range set {
		paths = append(paths, k)
	}
	sort.Strings(paths)
	return os.WriteFile(p, []byte(strings.Join(paths, "\n")+"\n"), 0o644)
}

// imageExecList returns the executable paths for an image, computing and
// caching them from its stored layer blobs when they are not on disk yet.
func imageExecList(root string, ref Ref, meta *ImageMeta) map[string]bool {
	p := filepath.Join(ref.Dir(root), "exec.txt")
	if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
		return readExecList(p)
	}
	set := map[string]bool{}
	digests := meta.LayerDigests
	if len(digests) == 0 {
		return set
	}
	for _, d := range digests {
		if err := collectExecPaths(blobPath(root, d), set); err != nil {
			return set
		}
	}
	_ = writeExecList(p, set)
	return set
}

// targetPath resolves a tar entry name inside dest, rejecting escapes.
func targetPath(dest, name string) (string, error) {
	clean := filepath.Clean("/" + filepath.FromSlash(name))
	p := filepath.Join(dest, clean)
	if p != dest && !strings.HasPrefix(p, dest+string(filepath.Separator)) {
		return "", fmt.Errorf("unsafe path %q", name)
	}
	return p, nil
}

// removeAllForce clears the read-only attribute before deleting, because
// Windows refuses to remove read-only layer files otherwise.
func removeAllForce(p string) error {
	if _, err := os.Lstat(p); err != nil {
		return nil
	}
	_ = filepath.WalkDir(p, func(cur string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		_ = os.Chmod(cur, 0o666)
		return nil
	})
	err := os.RemoveAll(p)
	if err != nil {
		return err
	}
	return nil
}
