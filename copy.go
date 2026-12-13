package gocker

import (
	"archive/tar"
	"compress/bzip2"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ---- path safety -----------------------------------------------------------

func cleanContainerPath(p string) string {
	return path.Clean("/" + strings.TrimSpace(filepath.ToSlash(p)))
}

func splitRawPath(p string) []string {
	var out []string
	for _, c := range strings.Split(filepath.ToSlash(p), "/") {
		if c == "" || c == "." {
			continue
		}
		out = append(out, c)
	}
	return out
}

// resolveInRoot resolves a container-absolute path below root, following
// symlinks without ever escaping root. Absolute symlink targets are remapped
// to root (chroot semantics); ".." is clamped at root.
func resolveInRoot(root, p string, followFinal bool) (string, error) {
	if r, err := filepath.EvalSymlinks(root); err == nil {
		root = r
	} else {
		root = filepath.Clean(root)
	}
	cur := root
	comps := splitRawPath(cleanContainerPath(p))
	depth := 0
	for i := 0; i < len(comps); i++ {
		c := comps[i]
		if c == ".." {
			if cur != root {
				cur = filepath.Dir(cur)
			}
			continue
		}
		next := filepath.Join(cur, c)
		fi, err := os.Lstat(next)
		if err != nil {
			cur = next
			continue
		}
		if fi.Mode()&os.ModeSymlink == 0 {
			cur = next
			continue
		}
		if i == len(comps)-1 && !followFinal {
			return next, nil
		}
		depth++
		if depth > 255 {
			return "", fmt.Errorf("too many levels of symbolic links resolving %q", p)
		}
		target, err := os.Readlink(next)
		if err != nil {
			return "", err
		}
		if filepath.IsAbs(target) {
			cur = root
		}
		rest := splitRawPath(target)
		comps = append(rest, comps[i+1:]...)
		i = -1
	}
	return cur, nil
}

func mkdirContainer(root, p string, perm os.FileMode) error {
	target, err := resolveInRoot(root, p, true)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(longPath(target), perm); err != nil {
		return err
	}
	return os.Chmod(target, perm)
}

func chmodContainer(root, p string, mode os.FileMode) {
	if target, err := resolveInRoot(root, p, true); err == nil {
		_ = os.Chmod(target, mode)
	}
}

// parseFileMode parses an octal --chmod value.
func parseFileMode(s string) (os.FileMode, error) {
	s = strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(s), "0o"), "0O")
	v, err := strconv.ParseUint(s, 8, 32)
	if err != nil || v > 0o7777 {
		return 0, fmt.Errorf("invalid file mode %q", s)
	}
	return os.FileMode(v), nil
}

// ---- .dockerignore ---------------------------------------------------------

type ignoreRule struct {
	neg     bool
	pattern string
	re      *regexp.Regexp
}

type ignoreRules struct {
	rules []ignoreRule
}

func loadIgnoreRules(dir string) *ignoreRules {
	for _, name := range []string{".dockerignore", ".gockerignore"} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		return compileIgnoreRules(string(data))
	}
	return nil
}

func compileIgnoreRules(text string) *ignoreRules {
	ir := &ignoreRules{}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		neg := false
		if strings.HasPrefix(line, "!") {
			neg = true
			line = strings.TrimSpace(line[1:])
		}
		line = filepath.ToSlash(line)
		line = strings.TrimPrefix(line, "./")
		line = strings.TrimPrefix(line, "/")
		line = strings.TrimSuffix(line, "/")
		if line == "" {
			continue
		}
		re, err := regexp.Compile(globToRegex(line))
		if err != nil {
			continue
		}
		ir.rules = append(ir.rules, ignoreRule{neg: neg, pattern: line, re: re})
	}
	if len(ir.rules) == 0 {
		return nil
	}
	return ir
}

func globToRegex(p string) string {
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(p); i++ {
		c := p[i]
		switch c {
		case '*':
			if i+1 < len(p) && p[i+1] == '*' {
				i++
				if i+1 < len(p) && p[i+1] == '/' {
					i++
					b.WriteString("(?:.*/)?")
				} else {
					b.WriteString(".*")
				}
			} else {
				b.WriteString("[^/]*")
			}
		case '?':
			b.WriteString("[^/]")
		case '[', ']':
			b.WriteByte(c)
		case '.', '+', '(', ')', '|', '^', '$', '{', '}', '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
		default:
			b.WriteByte(c)
		}
	}
	b.WriteString("$")
	return b.String()
}

func (ir *ignoreRules) ignored(rel string) bool {
	if ir == nil {
		return false
	}
	rel = strings.TrimPrefix(filepath.ToSlash(rel), "./")
	if rel == "" || rel == "." {
		return false
	}
	parts := strings.Split(rel, "/")
	ignored := false
	for i := 1; i <= len(parts); i++ {
		sub := strings.Join(parts[:i], "/")
		for _, r := range ir.rules {
			match := r.re.MatchString(sub)
			if !match && !strings.Contains(r.pattern, "/") {
				match = r.re.MatchString(parts[i-1])
			}
			if match {
				ignored = !r.neg
			}
		}
	}
	return ignored
}

// ---- COPY / ADD ------------------------------------------------------------

type copyOptions struct {
	from  string
	chown string // parsed for compatibility; Windows has no uid/gid
	chmod string
}

func parseCopyOptions(args string) (copyOptions, []string, string, error) {
	t := strings.TrimSpace(args)
	// JSON form: COPY ["src", "dest"] (optionally preceded by flags).
	if idx := strings.IndexByte(t, '['); idx >= 0 {
		if flagWords, err := splitWords(strings.TrimSpace(t[:idx])); err == nil {
			if o, rest, err := parseCopyFlags(flagWords); err == nil && len(rest) == 0 {
				var arr []string
				if err := json.Unmarshal([]byte(t[idx:]), &arr); err == nil && len(arr) >= 2 {
					return o, arr[:len(arr)-1], arr[len(arr)-1], nil
				}
			}
		}
	}

	words, err := splitWords(args)
	if err != nil {
		return copyOptions{}, nil, "", err
	}
	o, rest, err := parseCopyFlags(words)
	if err != nil {
		return o, nil, "", err
	}
	if len(rest) < 2 {
		return o, nil, "", fmt.Errorf("expected at least one source and a destination")
	}
	return o, rest[:len(rest)-1], rest[len(rest)-1], nil
}

func parseCopyFlags(words []string) (copyOptions, []string, error) {
	var o copyOptions
	i := 0
	for i < len(words) && strings.HasPrefix(words[i], "--") {
		raw := strings.TrimPrefix(words[i], "--")
		name, val, has := strings.Cut(raw, "=")
		name = strings.ToLower(name)
		takesValue := name == "from" || name == "chown" || name == "chmod" || name == "exclude"
		if !has && takesValue {
			if i+1 >= len(words) {
				return o, nil, fmt.Errorf("--%s needs a value", name)
			}
			i++
			val = words[i]
			has = true
		}
		switch name {
		case "from":
			o.from = val
		case "chown":
			o.chown = val
		case "chmod":
			o.chmod = val
		case "exclude", "link", "parents", "keep-git-dir":
			// accepted but not meaningful here
		default:
			return o, nil, fmt.Errorf("unsupported flag --%s", name)
		}
		i++
	}
	return o, words[i:], nil
}

type copySource struct {
	hostPath string
	rel      string // slash-separated, relative to the source root
	url      string
}

func isURL(s string) bool {
	return strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://")
}

func hasGlobMeta(s string) bool {
	return strings.ContainsAny(s, "*?[")
}

func isTarFile(p string) bool {
	low := strings.ToLower(p)
	for _, ext := range []string{".tar", ".tar.gz", ".tgz", ".tar.bz2", ".tbz2", ".tbz", ".tar.xz", ".txz"} {
		if strings.HasSuffix(low, ext) {
			return true
		}
	}
	return false
}

// copyAdd implements COPY and ADD. isAdd enables URL downloads and local tar
// extraction.
func (b *builder) copyAdd(st *buildStage, ins Instruction, isAdd bool) error {
	opts, sources, dest, err := parseCopyOptions(ins.Args)
	if err != nil {
		return err
	}
	vars := b.vars(st)
	if opts.chown != "" {
		b.warn.warnf("COPY --chown is ignored on Windows (no uid/gid in the stored filesystem)")
	}

	srcRoot := b.contextDir
	fromElsewhere := false
	if opts.from != "" {
		fromElsewhere = true
		from := expandVars(opts.from, vars)
		if s := b.lookupStage(from); s != nil {
			srcRoot = s.rootfs
		} else {
			ref, err := ParseRef(from)
			if err != nil {
				return fmt.Errorf("--from: %w", err)
			}
			_, rootfs, err := resolveImageRootfs(b.root, ref, b.out)
			if err != nil {
				return fmt.Errorf("--from %s: %w", from, err)
			}
			srcRoot = rootfs
		}
	}

	destStr := expandVars(dest, vars)
	workdir := st.workdir
	if workdir == "" {
		workdir = "/"
	}
	destCont := destStr
	if !strings.HasPrefix(destCont, "/") {
		destCont = path.Join(workdir, destCont)
	}
	destCont = cleanContainerPath(destCont)
	destIsDirHint := strings.HasSuffix(destStr, "/")

	var (
		chmod    os.FileMode
		chmodSet bool
	)
	if opts.chmod != "" {
		chmod, err = parseFileMode(expandVars(opts.chmod, vars))
		if err != nil {
			return fmt.Errorf("--chmod: %w", err)
		}
		chmodSet = true
	}

	var entries []copySource
	for _, raw := range sources {
		src := expandVars(raw, vars)
		if isAdd && isURL(src) {
			entries = append(entries, copySource{url: src})
			continue
		}
		relPattern := strings.TrimPrefix(filepath.ToSlash(src), "/")
		pattern := filepath.Join(srcRoot, filepath.FromSlash(relPattern))
		matches, gerr := filepath.Glob(pattern)
		if gerr != nil {
			return fmt.Errorf("invalid source pattern %q: %w", src, gerr)
		}
		if len(matches) == 0 {
			if hasGlobMeta(relPattern) {
				return fmt.Errorf("no source files match %q", src)
			}
			matches = []string{pattern}
		}
		for _, m := range matches {
			rel, err := filepath.Rel(srcRoot, m)
			if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return fmt.Errorf("source %q escapes the build context", src)
			}
			if b.ignore != nil && !fromElsewhere && b.ignore.ignored(filepath.ToSlash(rel)) {
				if !hasGlobMeta(relPattern) {
					return fmt.Errorf("source %q is excluded by .dockerignore", src)
				}
				continue
			}
			entries = append(entries, copySource{hostPath: m, rel: filepath.ToSlash(rel)})
		}
	}
	if len(entries) == 0 {
		return fmt.Errorf("no source files were specified")
	}

	destHost, err := resolveInRoot(st.rootfs, destCont, true)
	if err != nil {
		return err
	}
	var destExists, destIsDir bool
	if fi, err := os.Stat(destHost); err == nil {
		destExists = true
		destIsDir = fi.IsDir()
	}
	if len(entries) > 1 && destExists && !destIsDir {
		return fmt.Errorf("destination %s must be a directory", destCont)
	}
	if len(entries) > 1 || destIsDirHint {
		destIsDir = true
	}
	if destIsDir && !destExists {
		if err := mkdirContainer(st.rootfs, destCont, 0o755); err != nil {
			return err
		}
		destExists = true
	}

	// ADD auto-extracts a single local tar archive into the destination.
	if isAdd && len(entries) == 1 && entries[0].url == "" && isTarFile(entries[0].hostPath) {
		if destExists && !destIsDir {
			return fmt.Errorf("cannot extract archive onto non-directory %s", destCont)
		}
		if !destExists {
			if err := mkdirContainer(st.rootfs, destCont, 0o755); err != nil {
				return err
			}
		}
		return b.extractArchive(st, entries[0].hostPath, destCont, chmodSet, chmod)
	}

	for _, e := range entries {
		if e.url != "" {
			target := destCont
			if destIsDir {
				name := "download"
				if u, err := url.Parse(e.url); err == nil && path.Base(u.Path) != "." && path.Base(u.Path) != "/" {
					name = path.Base(u.Path)
				}
				target = path.Join(destCont, name)
			}
			if err := b.downloadTo(st, e.url, target, chmod, chmodSet); err != nil {
				return err
			}
			continue
		}

		fi, err := os.Lstat(e.hostPath)
		if err != nil {
			return err
		}
		target := destCont
		if fi.IsDir() {
			if destExists && !destIsDir {
				return fmt.Errorf("cannot copy directory %s onto non-directory %s", e.rel, destCont)
			}
			applyIgnore := b.ignore != nil && !fromElsewhere
			if err := b.copyEntry(st, e.hostPath, e.rel, destCont, chmodSet, chmod, applyIgnore); err != nil {
				return err
			}
			continue
		}
		if destIsDir {
			target = path.Join(destCont, path.Base(e.rel))
		}
		if err := b.copyEntry(st, e.hostPath, e.rel, target, chmodSet, chmod, false); err != nil {
			return err
		}
	}
	return nil
}

func (b *builder) copyEntry(st *buildStage, srcAbs, srcRel, destCont string, chmodSet bool, chmod os.FileMode, applyIgnore bool) error {
	if applyIgnore && b.ignore != nil && b.ignore.ignored(srcRel) {
		return nil
	}
	fi, err := os.Lstat(srcAbs)
	if err != nil {
		return err
	}
	mode := fi.Mode().Perm()
	if chmodSet {
		mode = chmod
	}

	switch {
	case fi.Mode()&os.ModeSymlink != 0:
		link, err := os.Readlink(srcAbs)
		if err != nil {
			return err
		}
		if err := mkdirContainer(st.rootfs, path.Dir(destCont), 0o755); err != nil {
			return err
		}
		target, err := resolveInRoot(st.rootfs, destCont, false)
		if err != nil {
			return err
		}
		_ = os.RemoveAll(target)
		if err := os.Symlink(link, target); err == nil {
			return nil
		}
		// Windows refuses symlink creation without Developer Mode or admin.
		// Copy what the link pointed at so the stage stays usable.
		resolved := link
		if !filepath.IsAbs(resolved) {
			resolved = filepath.Join(filepath.Dir(srcAbs), link)
		}
		if fi, err := os.Stat(resolved); err == nil {
			if fi.IsDir() {
				return b.copyEntry(st, resolved, srcRel, destCont, chmodSet, chmod, applyIgnore)
			}
			return copyFile(resolved, target)
		}
		b.warn.warnf("symlinks are not supported here; skipping %q", srcRel)
		return nil

	case fi.IsDir():
		if err := mkdirContainer(st.rootfs, destCont, mode); err != nil {
			return err
		}
		if chmodSet {
			chmodContainer(st.rootfs, destCont, chmod)
		}
		entries, err := os.ReadDir(srcAbs)
		if err != nil {
			return err
		}
		for _, de := range entries {
			if err := b.copyEntry(st,
				filepath.Join(srcAbs, de.Name()),
				path.Join(srcRel, de.Name()),
				path.Join(destCont, de.Name()),
				chmodSet, chmod, applyIgnore); err != nil {
				return err
			}
		}
		return nil

	case fi.Mode().IsRegular():
		if err := mkdirContainer(st.rootfs, path.Dir(destCont), 0o755); err != nil {
			return err
		}
		target, err := resolveInRoot(st.rootfs, destCont, true)
		if err != nil {
			return err
		}
		_ = os.RemoveAll(target)
		in, err := os.Open(srcAbs)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(longPath(target), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			out.Close()
			return err
		}
		if err := out.Close(); err != nil {
			return err
		}
		_ = os.Chmod(target, mode)
		return nil

	default:
		// Sockets/devices in a build context are not copied.
		return nil
	}
}

func (b *builder) downloadTo(st *buildStage, rawURL, destCont string, chmod os.FileMode, chmodSet bool) error {
	client := &http.Client{Timeout: 10 * time.Minute}
	resp, err := client.Get(rawURL)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: %s", rawURL, resp.Status)
	}
	if err := mkdirContainer(st.rootfs, path.Dir(destCont), 0o755); err != nil {
		return err
	}
	target, err := resolveInRoot(st.rootfs, destCont, true)
	if err != nil {
		return err
	}
	_ = os.RemoveAll(target)
	mode := os.FileMode(0o600)
	if chmodSet {
		mode = chmod
	}
	out, err := os.OpenFile(longPath(target), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, resp.Body); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	_ = os.Chmod(target, mode)
	return nil
}

// ---- ADD archive extraction ------------------------------------------------

func (b *builder) extractArchive(st *buildStage, archive, destCont string, chmodSet bool, chmod os.FileMode) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()

	low := strings.ToLower(archive)
	var r io.Reader = f
	switch {
	case strings.HasSuffix(low, ".tar.gz"), strings.HasSuffix(low, ".tgz"):
		zr, err := gzip.NewReader(f)
		if err != nil {
			return err
		}
		defer zr.Close()
		r = zr
	case strings.HasSuffix(low, ".tar.bz2"), strings.HasSuffix(low, ".tbz2"), strings.HasSuffix(low, ".tbz"):
		r = bzip2.NewReader(f)
	case strings.HasSuffix(low, ".tar.xz"), strings.HasSuffix(low, ".txz"):
		return fmt.Errorf("xz-compressed archives are not supported")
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
		if err := b.extractEntryToRoot(st.rootfs, destCont, hdr, tr, chmodSet, chmod); err != nil {
			return fmt.Errorf("%s: %w", hdr.Name, err)
		}
	}
}

func (b *builder) extractEntryToRoot(root, destCont string, hdr *tar.Header, r io.Reader, chmodSet bool, chmod os.FileMode) error {
	cont := path.Join(destCont, cleanContainerPath(hdr.Name))
	mode := os.FileMode(hdr.Mode).Perm()
	if chmodSet {
		mode = chmod
	}

	switch hdr.Typeflag {
	case tar.TypeDir:
		if err := mkdirContainer(root, cont, mode); err != nil {
			return err
		}
		_ = os.Chtimes(mustResolve(root, cont), hdr.ModTime, hdr.ModTime)
		return nil

	case tar.TypeReg:
		if err := mkdirContainer(root, path.Dir(cont), 0o755); err != nil {
			return err
		}
		target, err := resolveInRoot(root, cont, true)
		if err != nil {
			return err
		}
		_ = os.RemoveAll(target)
		out, err := os.OpenFile(longPath(target), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, r); err != nil {
			out.Close()
			return err
		}
		if err := out.Close(); err != nil {
			return err
		}
		_ = os.Chmod(target, mode)
		_ = os.Chtimes(target, hdr.ModTime, hdr.ModTime)
		return nil

	case tar.TypeSymlink:
		if err := mkdirContainer(root, path.Dir(cont), 0o755); err != nil {
			return err
		}
		target, err := resolveInRoot(root, cont, false)
		if err != nil {
			return err
		}
		_ = os.RemoveAll(target)
		if err := os.Symlink(hdr.Linkname, target); err != nil {
			b.warn.warnf("symlinks are not supported here; skipping %q", hdr.Name)
		}
		return nil

	case tar.TypeLink:
		srcCont := path.Join(destCont, cleanContainerPath(hdr.Linkname))
		src, err := resolveInRoot(root, srcCont, true)
		if err != nil {
			return err
		}
		if err := mkdirContainer(root, path.Dir(cont), 0o755); err != nil {
			return err
		}
		target, err := resolveInRoot(root, cont, false)
		if err != nil {
			return err
		}
		_ = os.RemoveAll(target)
		if err := os.Link(src, target); err != nil {
			if err := copyFile(src, target); err != nil {
				b.warn.warnf("hard links are not supported here; skipping %q", hdr.Name)
			}
		}
		return nil

	case tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
		b.warn.warnf("device nodes and FIFOs are skipped on Windows (first: %q)", hdr.Name)
		return nil

	default:
		return nil
	}
}

func mustResolve(root, cont string) string {
	p, _ := resolveInRoot(root, cont, true)
	return p
}
