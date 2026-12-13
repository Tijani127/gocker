package gocker

import (
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// ImageMeta is what we persist about a pulled or built image.
type ImageMeta struct {
	Ref          string            `json:"ref"`
	ConfigDigest string            `json:"configDigest"`
	Created      time.Time         `json:"created"`
	Size         int64             `json:"size"`
	Layers       int               `json:"layers"`
	LayerDigests []string          `json:"layerDigests,omitempty"`
	OS           string            `json:"os,omitempty"`
	Architecture string            `json:"architecture,omitempty"`
	Env          []string          `json:"env,omitempty"`
	Cmd          []string          `json:"cmd,omitempty"`
	Entrypoint   []string          `json:"entrypoint,omitempty"`
	WorkingDir   string            `json:"workingDir,omitempty"`
	User         string            `json:"user,omitempty"`
	Labels       map[string]string `json:"labels,omitempty"`
	ExposedPorts []string          `json:"exposedPorts,omitempty"`
	Volumes      []string          `json:"volumes,omitempty"`
	OnBuild      []string          `json:"onBuild,omitempty"`
}

type imageConfigDoc struct {
	Created      string `json:"created"`
	OS           string `json:"os"`
	Architecture string `json:"architecture"`
	Config       struct {
		Env          []string          `json:"Env"`
		Cmd          []string          `json:"Cmd"`
		Entrypoint   []string          `json:"Entrypoint"`
		WorkingDir   string            `json:"WorkingDir"`
		User         string            `json:"User"`
		Labels       map[string]string `json:"Labels"`
		ExposedPorts map[string]any    `json:"ExposedPorts"`
		Volumes      map[string]any    `json:"Volumes"`
		OnBuild      []string          `json:"OnBuild"`
	} `json:"config"`
}

// LoadImage loads locally cached image metadata for ref.
func LoadImage(root string, ref Ref) (*ImageMeta, error) {
	b, err := os.ReadFile(filepath.Join(ref.Dir(root), "meta.json"))
	if err != nil {
		return nil, err
	}
	var m ImageMeta
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

// ListImages returns metadata for every image in the local store.
func ListImages(root string) ([]*ImageMeta, error) {
	var out []*ImageMeta
	imagesDir := filepath.Join(root, "images")
	err := filepath.WalkDir(imagesDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if d.IsDir() || d.Name() != "meta.json" {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		var m ImageMeta
		if err := json.Unmarshal(b, &m); err != nil {
			return nil // ignore broken metadata
		}
		out = append(out, &m)
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Ref < out[j].Ref })
	return out, nil
}

// Pull downloads an image from its registry into the local store.
func Pull(refStr string, out io.Writer) (*ImageMeta, error) {
	ref, err := ParseRef(refStr)
	if err != nil {
		return nil, err
	}
	root, err := Root()
	if err != nil {
		return nil, err
	}

	dir := ref.Dir(root)
	rootfs := filepath.Join(dir, "rootfs")
	if m, err := LoadImage(root, ref); err == nil {
		if _, err := os.Stat(rootfs); err == nil {
			fmt.Fprintf(out, "%s is already present\n", ref)
			return m, nil
		}
	}

	fmt.Fprintf(out, "Pulling %s\n", ref)
	c := newRegistryClient(ref, out)
	mf, err := c.fetchManifest()
	if err != nil {
		return nil, err
	}
	if mf.Config.Digest == "" {
		return nil, fmt.Errorf("registry returned a manifest without a config")
	}

	cfgBlob := blobPath(root, mf.Config.Digest)
	if err := c.downloadBlob(mf.Config.Digest, cfgBlob); err != nil {
		return nil, err
	}
	rawCfg, err := os.ReadFile(cfgBlob)
	if err != nil {
		return nil, err
	}
	var doc imageConfigDoc
	if err := json.Unmarshal(rawCfg, &doc); err != nil {
		return nil, fmt.Errorf("parse image config: %w", err)
	}

	layerBlobs := make([]string, 0, len(mf.Layers))
	layerDigests := make([]string, 0, len(mf.Layers))
	var total int64
	for i, l := range mf.Layers {
		fmt.Fprintf(out, "  layer %d/%d %s (%s)\n", i+1, len(mf.Layers), shortDigest(l.Digest), humanSize(l.Size))
		p := blobPath(root, l.Digest)
		if err := c.downloadBlob(l.Digest, p); err != nil {
			return nil, err
		}
		layerBlobs = append(layerBlobs, p)
		layerDigests = append(layerDigests, l.Digest)
		total += l.Size
	}

	tmpRoot := filepath.Join(dir, ".rootfs-tmp")
	if err := os.RemoveAll(tmpRoot); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(tmpRoot, 0o755); err != nil {
		return nil, err
	}
	fmt.Fprintf(out, "Extracting %d layer(s)...\n", len(layerBlobs))
	warn := &warnOnce{out: out}
	for _, p := range layerBlobs {
		if err := applyLayer(p, tmpRoot, warn); err != nil {
			os.RemoveAll(tmpRoot)
			return nil, err
		}
	}
	if err := os.RemoveAll(rootfs); err != nil {
		return nil, err
	}
	if err := moveDir(tmpRoot, rootfs); err != nil {
		return nil, err
	}

	created := time.Now()
	if doc.Created != "" {
		if t, err := time.Parse(time.RFC3339Nano, doc.Created); err == nil {
			created = t
		}
	}
	meta := &ImageMeta{
		Ref:          ref.String(),
		ConfigDigest: mf.Config.Digest,
		Created:      created,
		Size:         total,
		Layers:       len(layerBlobs),
		LayerDigests: layerDigests,
		OS:           doc.OS,
		Architecture: doc.Architecture,
		Env:          doc.Config.Env,
		Cmd:          doc.Config.Cmd,
		Entrypoint:   doc.Config.Entrypoint,
		WorkingDir:   doc.Config.WorkingDir,
		User:         doc.Config.User,
		Labels:       doc.Config.Labels,
		ExposedPorts: sortedKeys(doc.Config.ExposedPorts),
		Volumes:      sortedKeys(doc.Config.Volumes),
		OnBuild:      doc.Config.OnBuild,
	}
	if err := saveImageMeta(dir, meta); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), rawCfg, 0o644); err != nil {
		return nil, err
	}
	execs := map[string]bool{}
	for _, p := range layerBlobs {
		if err := collectExecPaths(p, execs); err != nil {
			break
		}
	}
	if err := writeExecList(filepath.Join(dir, "exec.txt"), execs); err != nil {
		return nil, err
	}

	fmt.Fprintf(out, "Done: %s (%s)\n", ref, humanSize(total))
	return meta, nil
}

// RemoveImage deletes an image from our store and asks the engine to drop the
// matching tag.
func RemoveImage(target string, force bool) error {
	root, err := Root()
	if err != nil {
		return err
	}
	ref, err := ParseRef(target)
	if err != nil {
		return err
	}
	dir := ref.Dir(root)
	if _, err := os.Stat(dir); err != nil {
		return fmt.Errorf("no such image %q", target)
	}
	if err := removeAllForce(dir); err != nil {
		return err
	}
	ctx, cancel := engineContext()
	defer cancel()
	cli, err := engineClient(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "gocker: warning: engine image tag not removed: %v\n", err)
		return nil
	}
	defer cli.Close()
	if err := engineRemoveImage(ctx, cli, ref.EngineTag(), force); err != nil {
		fmt.Fprintf(os.Stderr, "gocker: warning: engine image tag not removed: %v\n", err)
	}
	return nil
}

func saveImageMeta(dir string, meta *ImageMeta) error {
	b, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "meta.json"), append(b, '\n'), 0o644)
}

func sortedKeys(m map[string]any) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// warnOnce de-duplicates extraction warnings so one line is printed per kind.
type warnOnce struct {
	out  io.Writer
	seen map[string]bool
}

func (w *warnOnce) warnf(format string, args ...any) {
	if w == nil || w.out == nil {
		return
	}
	key := fmt.Sprintf(format, args...)
	if w.seen == nil {
		w.seen = map[string]bool{}
	}
	if w.seen[key] {
		return
	}
	w.seen[key] = true
	fmt.Fprintf(w.out, "gocker: warning: %s\n", key)
}
