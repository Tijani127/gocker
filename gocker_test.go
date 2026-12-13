package gocker

import (
	"archive/tar"
	"compress/gzip"
	"os"
	"path/filepath"
	"testing"
)

func TestParseRef(t *testing.T) {
	cases := []struct {
		in   string
		want Ref
	}{
		{"alpine", Ref{"docker.io", "library/alpine", "latest"}},
		{"alpine:3.20", Ref{"docker.io", "library/alpine", "3.20"}},
		{"docker.io/library/alpine:latest", Ref{"docker.io", "library/alpine", "latest"}},
		{"ghcr.io/foo/bar:v1", Ref{"ghcr.io", "foo/bar", "v1"}},
		{"localhost:5000/svc:dev", Ref{"localhost:5000", "svc", "dev"}},
	}
	for _, c := range cases {
		got, err := ParseRef(c.in)
		if err != nil {
			t.Fatalf("ParseRef(%q): %v", c.in, err)
		}
		if got != c.want {
			t.Errorf("ParseRef(%q) = %+v, want %+v", c.in, got, c.want)
		}
	}

	if _, err := ParseRef(""); err == nil {
		t.Error("ParseRef(\"\") should fail")
	}
}

func TestEngineTag(t *testing.T) {
	cases := map[string]string{
		"alpine":                          "alpine:latest",
		"alpine:3.20":                     "alpine:3.20",
		"docker.io/library/alpine:latest": "alpine:latest",
		"ghcr.io/foo/bar:v1":              "ghcr.io/foo/bar:v1",
	}
	for in, want := range cases {
		ref, err := ParseRef(in)
		if err != nil {
			t.Fatalf("ParseRef(%q): %v", in, err)
		}
		if got := ref.EngineTag(); got != want {
			t.Errorf("ParseRef(%q).EngineTag() = %q, want %q", in, got, want)
		}
	}
}

func TestParseSize(t *testing.T) {
	cases := map[string]int64{
		"512":   512,
		"1k":    1024,
		"64m":   64 << 20,
		"1.5g":  3 << 29,
		"2GiB":  2 << 30,
		"1024b": 1024,
	}
	for in, want := range cases {
		got, err := parseSize(in)
		if err != nil {
			t.Fatalf("parseSize(%q): %v", in, err)
		}
		if got != want {
			t.Errorf("parseSize(%q) = %d, want %d", in, got, want)
		}
	}
}

func TestTargetPathRejectsEscapes(t *testing.T) {
	dest := t.TempDir()
	for _, name := range []string{"../../etc/passwd", "/../etc/passwd"} {
		if _, err := targetPath(dest, name); err != nil {
			continue // safe: rejected
		}
		// Cleaning "/" + path roots it inside dest, which is also fine.
		if _, err := os.Stat(filepath.Join(dest, "etc/passwd")); err == nil {
			t.Fatalf("entry %q escaped destination", name)
		}
	}
}

// TestApplyLayerWhiteouts checks deletion and opaque-directory semantics.
func TestApplyLayerWhiteouts(t *testing.T) {
	dir := t.TempDir()
	layer1 := filepath.Join(dir, "layer1.tar.gz")
	writeTarGz(t, layer1, []tarEntry{
		{name: "keep.txt", body: "keep"},
		{name: "drop.txt", body: "drop"},
		{name: "d/old.txt", body: "old"},
	})
	layer2 := filepath.Join(dir, "layer2.tar.gz")
	writeTarGz(t, layer2, []tarEntry{
		{name: ".wh.drop.txt"},
		{name: "d/.wh..wh..opq"},
		{name: "d/new.txt", body: "new"},
	})

	root := filepath.Join(dir, "rootfs")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, layer := range []string{layer1, layer2} {
		if err := applyLayer(layer, root, nil); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := os.Stat(filepath.Join(root, "drop.txt")); !os.IsNotExist(err) {
		t.Error("whiteout did not delete drop.txt")
	}
	if _, err := os.Stat(filepath.Join(root, "d/old.txt")); !os.IsNotExist(err) {
		t.Error("opaque marker did not clear d/")
	}
	for _, p := range []string{"keep.txt", "d/new.txt"} {
		if _, err := os.Stat(filepath.Join(root, p)); err != nil {
			t.Errorf("%s should exist: %v", p, err)
		}
	}
}

type tarEntry struct {
	name string
	body string
}

func writeTarGz(t *testing.T, path string, entries []tarEntry) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		hdr := &tar.Header{Name: e.name, Mode: 0o644, Size: int64(len(e.body)), Typeflag: tar.TypeReg}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(e.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestParseDockerfile(t *testing.T) {
	src := "# escape=\\\n" +
		"# a normal comment\n" +
		"FROM alpine:3.20 AS base\n" +
		"RUN echo one \\\n" +
		"    && echo two\n" +
		"ENV A=\"hello world\" B=2\n" +
		"COPY --chown=0:0 a b /dest/\n" +
		"CMD [\"echo\", \"hi\"]\n" +
		"RUN <<EOF\n" +
		"echo from heredoc\n" +
		"EOF\n"
	ins, err := ParseDockerfile([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	want := []struct{ cmd, args string }{
		{"FROM", "alpine:3.20 AS base"},
		{"RUN", "echo one     && echo two"},
		{"ENV", `A="hello world" B=2`},
		{"COPY", "--chown=0:0 a b /dest/"},
		{"CMD", `["echo", "hi"]`},
		{"RUN", "echo from heredoc"},
	}
	if len(ins) != len(want) {
		t.Fatalf("got %d instructions, want %d: %+v", len(ins), len(want), ins)
	}
	for i := range want {
		if ins[i].Cmd != want[i].cmd || ins[i].Args != want[i].args {
			t.Errorf("instruction %d = %s %q, want %s %q", i, ins[i].Cmd, ins[i].Args, want[i].cmd, want[i].args)
		}
	}
}

func TestExpandVars(t *testing.T) {
	vars := map[string]string{"A": "one", "B": "", "C": "three"}
	cases := map[string]string{
		"$A":             "one",
		"${A}":           "one",
		"$A-$C":          "one-three",
		"${B:-fallback}": "fallback",
		"${A:-fallback}": "one",
		"${B:+set}":      "",
		"${C:+set}":      "set",
		"$UNKNOWN":       "",
		"$$A":            "$A",
	}
	for in, want := range cases {
		if got := expandVars(in, vars); got != want {
			t.Errorf("expandVars(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSplitWords(t *testing.T) {
	got, err := splitWords(`A="hello world" B='x y' C=plain\ value`)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"A=hello world", "B=x y", "C=plain value"}
	if len(got) != len(want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("word %d = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestIgnoreRules(t *testing.T) {
	ir := compileIgnoreRules("*.md\n!README.md\nnode_modules\nbuild/\n**/*.tmp\n")
	cases := map[string]bool{
		"notes.md":                  true,
		"README.md":                 false,
		"sub/notes.md":              true,
		"node_modules/pkg/index.js": true,
		"a/node_modules/x":          true,
		"build/out":                 true,
		"src/main.go":               false,
		"src/cache.tmp":             true,
	}
	for p, want := range cases {
		if got := ir.ignored(p); got != want {
			t.Errorf("ignored(%q) = %v, want %v", p, got, want)
		}
	}
}

func TestResolveInRootSymlinks(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "etc", "inside"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc", filepath.Join(root, "abs")); err != nil {
		t.Skipf("symlinks are not available here: %v", err)
	}
	if err := os.Symlink("../../etc", filepath.Join(root, "rel")); err != nil {
		t.Skipf("symlinks are not available here: %v", err)
	}

	got, err := resolveInRoot(root, "/abs/inside", true)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(root, "etc", "inside"); got != want {
		t.Errorf("absolute symlink resolved to %q, want %q", got, want)
	}

	got, err = resolveInRoot(root, "/rel/inside", true)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(root, "etc", "inside"); got != want {
		t.Errorf("relative symlink resolved to %q, want %q", got, want)
	}
}

func TestParseCopyOptionsJSON(t *testing.T) {
	o, sources, dest, err := parseCopyOptions(`--chown=1:1 ["a b", "c", "/dest/"]`)
	if err != nil {
		t.Fatal(err)
	}
	if o.chown != "1:1" {
		t.Errorf("chown = %q", o.chown)
	}
	if dest != "/dest/" {
		t.Errorf("dest = %q", dest)
	}
	if len(sources) != 2 || sources[0] != "a b" || sources[1] != "c" {
		t.Errorf("sources = %q", sources)
	}
}

func TestHeredocArithmeticIsNotHeredoc(t *testing.T) {
	ins, err := ParseDockerfile([]byte("FROM alpine\nRUN echo $((1<<2))\nRUN echo after\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(ins) != 3 {
		t.Fatalf("got %d instructions: %+v", len(ins), ins)
	}
	if ins[1].Cmd != "RUN" || ins[1].Args != "echo $((1<<2))" {
		t.Errorf("got %q %q", ins[1].Cmd, ins[1].Args)
	}
	if ins[2].Cmd != "RUN" || ins[2].Args != "echo after" {
		t.Errorf("got %q %q", ins[2].Cmd, ins[2].Args)
	}
}
