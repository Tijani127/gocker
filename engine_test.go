package gocker

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/docker/docker/api/types/container"
)

// fakeEngine is a minimal Docker Engine API: enough of /_ping, /info,
// /images/load and /images/{name}/json for the driver tests.
type fakeEngine struct {
	mu     sync.Mutex
	images map[string]bool
	loaded []string
	layers int
	osType string
}

func newFakeEngine() *fakeEngine {
	return &fakeEngine{images: map[string]bool{}, osType: "linux"}
}

func (f *fakeEngine) hasImage(tag string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.images[tag]
}

func (f *fakeEngine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	// The client prefixes versioned calls with /v1.xx; the ping is unversioned.
	if strings.HasPrefix(p, "/v1.") {
		if i := strings.Index(p[1:], "/"); i >= 0 {
			p = p[i+1:]
		}
	}

	switch {
	case p == "/_ping":
		w.Header().Set("Api-Version", "1.47")
		w.Header().Set("Ostype", "linux")
		w.Header().Set("Docker-Experimental", "false")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("OK"))

	case p == "/info":
		writeJSON(w, http.StatusOK, map[string]any{
			"OSType":        f.osType,
			"Architecture":  "x86_64",
			"ServerVersion": "29.10.1",
		})

	case p == "/images/load" && r.Method == http.MethodPost:
		f.load(w, r)

	case strings.HasPrefix(p, "/images/") && strings.HasSuffix(p, "/json"):
		name := strings.TrimSuffix(strings.TrimPrefix(p, "/images/"), "/json")
		if unescaped, err := url.PathUnescape(name); err == nil {
			name = unescaped
		}
		if f.hasImage(name) {
			writeJSON(w, http.StatusOK, map[string]any{"Id": "sha256:" + strings.Repeat("ab", 32)})
			return
		}
		writeJSON(w, http.StatusNotFound, map[string]any{"message": "No such image: " + name})

	default:
		writeJSON(w, http.StatusNotFound, map[string]any{"message": "unexpected path " + r.URL.Path})
	}
}

// load parses the docker-save tar, verifies every layer's sha256 against the
// diff id in its name, and remembers the repo tag.
func (f *fakeEngine) load(w http.ResponseWriter, r *http.Request) {
	tr := tar.NewReader(r.Body)
	files := map[string][]byte{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"message": "bad tar: " + err.Error()})
			return
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		raw, err := io.ReadAll(tr)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"message": err.Error()})
			return
		}
		files[hdr.Name] = raw
	}

	var manifest []struct {
		Config   string   `json:"Config"`
		RepoTags []string `json:"RepoTags"`
		Layers   []string `json:"Layers"`
	}
	raw, ok := files["manifest.json"]
	if !ok {
		writeJSON(w, http.StatusOK, map[string]any{"error": "no manifest.json in upload"})
		return
	}
	if err := json.Unmarshal(raw, &manifest); err != nil || len(manifest) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"error": "unparsable manifest.json"})
		return
	}
	if _, ok := files[manifest[0].Config]; !ok {
		writeJSON(w, http.StatusOK, map[string]any{"error": "missing config blob " + manifest[0].Config})
		return
	}

	for _, layer := range manifest[0].Layers {
		content, ok := files[layer]
		if !ok {
			writeJSON(w, http.StatusOK, map[string]any{"error": "missing layer " + layer})
			return
		}
		dir := strings.TrimSuffix(layer, "/layer.tar")
		if !strings.HasSuffix(layer, "/layer.tar") || len(dir) != 64 {
			writeJSON(w, http.StatusOK, map[string]any{"error": "unexpected layer name " + layer})
			return
		}
		sum := sha256.Sum256(content)
		if got := hex.EncodeToString(sum[:]); got != dir {
			writeJSON(w, http.StatusOK, map[string]any{"error": "layer digest mismatch: got " + got + ", name " + dir})
			return
		}
		f.mu.Lock()
		f.layers++
		f.mu.Unlock()
	}

	f.mu.Lock()
	for _, tag := range manifest[0].RepoTags {
		f.images[tag] = true
		f.loaded = append(f.loaded, tag)
	}
	f.mu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{"stream": "Loaded image: " + strings.Join(manifest[0].RepoTags, ", ") + "\n"})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func TestEngineHostFromDockerHost(t *testing.T) {
	t.Setenv("DOCKER_HOST", "tcp://127.0.0.1:2375")
	got, err := engineHost()
	if err != nil {
		t.Fatal(err)
	}
	if got != "tcp://127.0.0.1:2375" {
		t.Errorf("engineHost() = %q, want the DOCKER_HOST value", got)
	}
}

func TestEngineHostFromDockerContext(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	t.Setenv("DOCKER_HOST", "")
	t.Setenv("DOCKER_CONTEXT", "")

	name := "desktop-linux"
	host := "npipe:////./pipe/dockerDesktopLinuxEngine"

	if err := os.MkdirAll(filepath.Join(home, ".docker"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := map[string]string{"currentContext": name}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".docker", "config.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}

	sum := sha256.Sum256([]byte(name))
	metaDir := filepath.Join(home, ".docker", "contexts", "meta", hex.EncodeToString(sum[:]))
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	meta := map[string]any{
		"Name": name,
		"Endpoints": map[string]any{
			"docker": map[string]string{"Host": host},
		},
	}
	raw, err = json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(metaDir, "meta.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}

	got, err := engineHost()
	if err != nil {
		t.Fatal(err)
	}
	if got != host {
		t.Errorf("engineHost() = %q, want the %s context endpoint %q", got, name, host)
	}
}

func TestEngineClientUnreachable(t *testing.T) {
	t.Setenv("DOCKER_HOST", "tcp://127.0.0.1:1")
	cli, err := engineClient(context.Background())
	if err == nil {
		cli.Close()
		t.Fatal("engineClient() succeeded against a closed port")
	}
	if !strings.Contains(err.Error(), "Start Docker Desktop") {
		t.Errorf("error should tell the user to start Docker Desktop, got: %v", err)
	}
}

func TestEngineClientRejectsWindowsEngine(t *testing.T) {
	fake := newFakeEngine()
	fake.osType = "windows"
	srv := httptest.NewServer(fake)
	defer srv.Close()

	t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(srv.URL, "http://"))
	cli, err := engineClient(context.Background())
	if err == nil {
		cli.Close()
		t.Fatal("engineClient() accepted a Windows engine")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "linux") {
		t.Errorf("error should explain the Linux engine requirement, got: %v", err)
	}
}

func TestEnsureEngineImageUploadsSaveTar(t *testing.T) {
	fake := newFakeEngine()
	srv := httptest.NewServer(fake)
	defer srv.Close()

	root := t.TempDir()
	ref, err := ParseRef("alpine:latest")
	if err != nil {
		t.Fatal(err)
	}
	dir := ref.Dir(root)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	content := []byte("hello from a layer\n")
	sum := sha256.Sum256(content)
	diffID := "sha256:" + hex.EncodeToString(sum[:])

	// Registry blobs are gzip-compressed; the save tar must decompress them.
	p := blobPath(root, diffID)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	blobFile, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	zw := gzip.NewWriter(blobFile)
	if _, err := zw.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := blobFile.Close(); err != nil {
		t.Fatal(err)
	}

	cfgJSON, err := buildConfigJSON(&ImageMeta{
		OS:           "linux",
		Architecture: "amd64",
		Env:          []string{"PATH=/bin"},
		Cmd:          []string{"/bin/sh"},
	}, []string{diffID})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), cfgJSON, 0o644); err != nil {
		t.Fatal(err)
	}

	meta := &ImageMeta{OS: "linux", Architecture: "amd64", LayerDigests: []string{diffID}}
	cli, err := newEngineClient("tcp://" + strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	if err := ensureEngineImage(context.Background(), cli, root, ref, meta); err != nil {
		t.Fatalf("ensureEngineImage: %v", err)
	}
	if !fake.hasImage("alpine:latest") {
		t.Fatal("the engine did not end up with alpine:latest")
	}
	if fake.layers != 1 {
		t.Errorf("engine verified %d layers, want 1", fake.layers)
	}

	// A second call must be a no-op: the engine already has the tag.
	if err := ensureEngineImage(context.Background(), cli, root, ref, meta); err != nil {
		t.Fatalf("second ensureEngineImage: %v", err)
	}
	if fake.layers != 1 {
		t.Errorf("second call re-uploaded layers: %d", fake.layers)
	}
}

func TestEnsureEngineImageDetectsLayerMismatch(t *testing.T) {
	fake := newFakeEngine()
	srv := httptest.NewServer(fake)
	defer srv.Close()

	root := t.TempDir()
	ref, err := ParseRef("alpine:latest")
	if err != nil {
		t.Fatal(err)
	}
	dir := ref.Dir(root)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	// The blob content does not hash to the diff id recorded in the config.
	content := []byte("payload\n")
	claimed := sha256.Sum256([]byte("something else"))
	diffID := "sha256:" + hex.EncodeToString(claimed[:])

	p := blobPath(root, diffID)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, content, 0o644); err != nil {
		t.Fatal(err)
	}

	cfgJSON, err := buildConfigJSON(&ImageMeta{OS: "linux", Architecture: "amd64"}, []string{diffID})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), cfgJSON, 0o644); err != nil {
		t.Fatal(err)
	}

	meta := &ImageMeta{OS: "linux", Architecture: "amd64", LayerDigests: []string{diffID}}
	cli, err := newEngineClient("tcp://" + strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	err = ensureEngineImage(context.Background(), cli, root, ref, meta)
	if err == nil {
		t.Fatal("ensureEngineImage accepted a corrupt layer")
	}
	if !strings.Contains(err.Error(), "diff id") {
		t.Errorf("error should name the diff id mismatch, got: %v", err)
	}
}

func TestWriteSaveTarNamesLayersByDiffID(t *testing.T) {
	dir := t.TempDir()
	content := []byte("layer content\n")
	sum := sha256.Sum256(content)
	diffID := "sha256:" + hex.EncodeToString(sum[:])

	blob := filepath.Join(dir, "blob")
	gz, err := os.Create(blob)
	if err != nil {
		t.Fatal(err)
	}
	zw := gzip.NewWriter(gz)
	if _, err := zw.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}

	cfgJSON, err := buildConfigJSON(&ImageMeta{OS: "linux", Architecture: "amd64"}, []string{diffID})
	if err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	if err := writeSaveTar(&buf, cfgJSON, "alpine:latest", []string{blob}, []string{diffID}); err != nil {
		t.Fatal(err)
	}

	tr := tar.NewReader(bytes.NewReader(buf.Bytes()))
	names := map[string][]byte{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		names[hdr.Name] = raw
	}

	layerName := hex.EncodeToString(sum[:]) + "/layer.tar"
	got, ok := names[layerName]
	if !ok {
		t.Fatalf("save tar has no layer %q; entries: %v", layerName, mapKeys(names))
	}
	if !bytes.Equal(got, content) {
		t.Errorf("layer content = %q, want %q (blob must be decompressed)", got, content)
	}

	manifest, ok := names["manifest.json"]
	if !ok {
		t.Fatal("save tar has no manifest.json")
	}
	var m []struct {
		Config   string   `json:"Config"`
		RepoTags []string `json:"RepoTags"`
		Layers   []string `json:"Layers"`
	}
	if err := json.Unmarshal(manifest, &m); err != nil {
		t.Fatal(err)
	}
	if len(m) != 1 || len(m[0].Layers) != 1 || m[0].Layers[0] != layerName {
		t.Errorf("manifest = %+v, want one layer %q", m, layerName)
	}
	if len(m[0].RepoTags) != 1 || m[0].RepoTags[0] != "alpine:latest" {
		t.Errorf("manifest RepoTags = %v", m[0].RepoTags)
	}
	if _, ok := names[m[0].Config]; !ok {
		t.Errorf("manifest references missing config %q", m[0].Config)
	}
}

func mapKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestEngineStreamError(t *testing.T) {
	cases := map[string]string{
		`{"stream":"Loading layer\n"}`:                                 "",
		`{"error":"failed to register layer: no space"}`:               "failed to register layer: no space",
		`{"stream":"x"}` + "\n" + `{"errorDetail":{"message":"boom"}}`: "boom",
		"": "",
	}
	for in, want := range cases {
		if got := engineStreamError([]byte(in)); got != want {
			t.Errorf("engineStreamError(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestStatsResult(t *testing.T) {
	prev := containerStatsSample(1000, 200, 800, 2)
	cur := containerStatsSample(2000, 300, 900, 2)
	// 100 CPU-ns per 1000 system-ns across 2 CPUs = 20%.
	res := statsResult(prev, cur)
	if res.CPUPercent < 19.9 || res.CPUPercent > 20.1 {
		t.Errorf("CPUPercent = %v, want ~20", res.CPUPercent)
	}
	if res.MemoryCurrent != 700 {
		t.Errorf("MemoryCurrent = %d, want 700 (usage minus page cache)", res.MemoryCurrent)
	}
	if res.MemoryMax != 4096 {
		t.Errorf("MemoryMax = %d, want 4096", res.MemoryMax)
	}
}

func containerStatsSample(system, cpu, mem uint64, cpus uint32) container.StatsResponse {
	var s container.StatsResponse
	s.CPUStats.SystemUsage = system
	s.CPUStats.CPUUsage.TotalUsage = cpu
	s.CPUStats.OnlineCPUs = cpus
	s.MemoryStats.Usage = mem
	s.MemoryStats.Limit = 4096
	s.MemoryStats.Stats = map[string]uint64{"cache": 200}
	return s
}

func TestRootfsLayerTarExecBits(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "run.sh"), []byte("#!/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "data.txt"), []byte("data\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "layer.tar")
	if _, _, err := rootfsLayerTar(root, dst, map[string]bool{"run.sh": true}); err != nil {
		t.Fatal(err)
	}

	f, err := os.Open(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	modes := map[string]int64{}
	tr := tar.NewReader(f)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		modes[hdr.Name] = hdr.Mode
	}
	if modes["run.sh"]&0o111 == 0 {
		t.Errorf("run.sh mode = %o, want an executable mode", modes["run.sh"])
	}
	if modes["data.txt"]&0o111 != 0 {
		t.Errorf("data.txt mode = %o, want a non-executable mode", modes["data.txt"])
	}
}

func TestSaveTarLayoutClassic(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{}
	write := func(name, body string) {
		p := filepath.Join(dir, fmt.Sprintf("f%d", len(files)))
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		files[name] = p
	}
	write("manifest.json", `[{"Config":"abc.json","RepoTags":["x:latest"],"Layers":["aaaa/layer.tar"]}]`)

	cfg, layers, err := saveTarLayout(files)
	if err != nil {
		t.Fatal(err)
	}
	if cfg != "abc.json" {
		t.Errorf("config = %q, want abc.json", cfg)
	}
	if len(layers) != 1 || layers[0] != "aaaa/layer.tar" {
		t.Errorf("layers = %v, want [aaaa/layer.tar]", layers)
	}
}

func TestSaveTarLayoutOCI(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{}
	write := func(name, body string) {
		p := filepath.Join(dir, fmt.Sprintf("f%d", len(files)))
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		files[name] = p
	}
	mfDigest := strings.Repeat("11", 32)
	cfgDigest := strings.Repeat("22", 32)
	layerDigest := strings.Repeat("33", 32)
	write("index.json", `{"manifests":[{"digest":"sha256:`+mfDigest+`"}]}`)
	write("blobs/sha256/"+mfDigest, `{"config":{"digest":"sha256:`+cfgDigest+`"},"layers":[{"digest":"sha256:`+layerDigest+`"}]}`)
	write("blobs/sha256/"+cfgDigest, `{"os":"linux","rootfs":{"diff_ids":["sha256:`+layerDigest+`"]}}`)
	write("blobs/sha256/"+layerDigest, "layer")

	cfg, layers, err := saveTarLayout(files)
	if err != nil {
		t.Fatal(err)
	}
	if want := "blobs/sha256/" + cfgDigest; cfg != want {
		t.Errorf("config = %q, want %q", cfg, want)
	}
	if len(layers) != 1 || layers[0] != "blobs/sha256/"+layerDigest {
		t.Errorf("layers = %v, want [blobs/sha256/%s]", layers, layerDigest)
	}
}
