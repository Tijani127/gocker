package gocker

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// storedConfig is the subset of an image config document (config.json) that
// gocker needs: enough to rebuild a docker-save tar and to describe the image.
type storedConfig struct {
	Created      string             `json:"created,omitempty"`
	Author       string             `json:"author,omitempty"`
	OS           string             `json:"os"`
	Architecture string             `json:"architecture"`
	Variant      string             `json:"variant,omitempty"`
	Config       storedImageConfig  `json:"config"`
	RootFS       storedRootFS       `json:"rootfs"`
	History      []storedHistoryRec `json:"history,omitempty"`
}

type storedImageConfig struct {
	Env          []string            `json:"Env,omitempty"`
	Cmd          []string            `json:"Cmd,omitempty"`
	Entrypoint   []string            `json:"Entrypoint,omitempty"`
	WorkingDir   string              `json:"WorkingDir,omitempty"`
	User         string              `json:"User,omitempty"`
	Labels       map[string]string   `json:"Labels,omitempty"`
	ExposedPorts map[string]struct{} `json:"ExposedPorts,omitempty"`
	Volumes      map[string]struct{} `json:"Volumes,omitempty"`
	OnBuild      []string            `json:"OnBuild,omitempty"`
	StopSignal   string              `json:"StopSignal,omitempty"`
	Shell        []string            `json:"Shell,omitempty"`
}

type storedRootFS struct {
	Type    string   `json:"type"`
	DiffIDs []string `json:"diff_ids"`
}

type storedHistoryRec struct {
	Created   string `json:"created,omitempty"`
	CreatedBy string `json:"created_by,omitempty"`
	Comment   string `json:"comment,omitempty"`
}

// readStoredConfig reads <imagedir>/config.json, the untouched config blob
// from the registry (or the synthesized one for built images).
func readStoredConfig(dir string) (*storedConfig, []byte, error) {
	p := filepath.Join(dir, "config.json")
	raw, err := os.ReadFile(longPath(p))
	if err != nil {
		return nil, nil, err
	}
	var doc storedConfig
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, nil, fmt.Errorf("parse %s: %w", p, err)
	}
	return &doc, raw, nil
}

// buildConfigJSON synthesizes an image config document for an image gocker
// built itself. diffIDs are the uncompressed layer digests, in order.
func buildConfigJSON(meta *ImageMeta, diffIDs []string) ([]byte, error) {
	osName := meta.OS
	if osName == "" {
		osName = "linux"
	}
	arch := meta.Architecture
	if arch == "" {
		arch = "amd64"
	}
	created := meta.Created
	if created.IsZero() {
		created = time.Now()
	}
	stamp := created.UTC().Format(time.RFC3339Nano)
	doc := storedConfig{
		Created:      stamp,
		OS:           osName,
		Architecture: arch,
		Config: storedImageConfig{
			Env:          meta.Env,
			Cmd:          meta.Cmd,
			Entrypoint:   meta.Entrypoint,
			WorkingDir:   meta.WorkingDir,
			User:         meta.User,
			Labels:       meta.Labels,
			ExposedPorts: stringSet(meta.ExposedPorts),
			Volumes:      stringSet(meta.Volumes),
			OnBuild:      meta.OnBuild,
		},
		RootFS:  storedRootFS{Type: "layers", DiffIDs: diffIDs},
		History: []storedHistoryRec{{Created: stamp, CreatedBy: "gocker build"}},
	}
	return json.Marshal(&doc)
}

func stringSet(list []string) map[string]struct{} {
	if len(list) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(list))
	for _, v := range list {
		if v != "" {
			out[v] = struct{}{}
		}
	}
	return out
}

// imageLayerBlobs returns, for an image in the local store, the blob paths to
// feed into a save tar and the matching uncompressed diff ids.
func imageLayerBlobs(root string, ref Ref, meta *ImageMeta) (blobs, diffIDs []string, err error) {
	doc, _, err := readStoredConfig(ref.Dir(root))
	if err != nil {
		return nil, nil, err
	}
	diffIDs = doc.RootFS.DiffIDs
	digests := meta.LayerDigests
	if len(digests) == 0 {
		// Legacy metadata without blob digests: the uncompressed digest is
		// the best guess we have.
		digests = diffIDs
	}
	if len(digests) != len(diffIDs) {
		return nil, nil, fmt.Errorf("image %s has %d layer blobs but %d diff ids", ref, len(digests), len(diffIDs))
	}
	for _, d := range digests {
		blobs = append(blobs, blobPath(root, d))
	}
	return blobs, diffIDs, nil
}

// writeSaveTar writes a `docker save` compatible tar for one image. The layer
// entries are named after the uncompressed diff ids, which is what the classic
// manifest.json format expects.
func writeSaveTar(w io.Writer, cfgJSON []byte, tag string, blobs, diffIDs []string) error {
	if len(blobs) != len(diffIDs) {
		return fmt.Errorf("save tar needs one diff id per layer: %d blobs, %d diff ids", len(blobs), len(diffIDs))
	}
	sum := sha256.Sum256(cfgJSON)
	cfgName := hex.EncodeToString(sum[:]) + ".json"

	tw := tar.NewWriter(w)
	if err := writeTarBytes(tw, cfgName, cfgJSON); err != nil {
		return err
	}

	layers := make([]string, 0, len(blobs))
	written := make(map[string]bool, len(blobs))
	for i, blob := range blobs {
		hexID := strings.TrimPrefix(diffIDs[i], "sha256:")
		if len(hexID) != 64 {
			return fmt.Errorf("invalid diff id %q", diffIDs[i])
		}
		name := hexID + "/layer.tar"
		layers = append(layers, name)
		if written[name] {
			continue
		}
		written[name] = true
		if err := writeLayerEntry(tw, name, blob, diffIDs[i]); err != nil {
			return err
		}
	}

	manifest := []map[string]any{{
		"Config":   cfgName,
		"RepoTags": []string{tag},
		"Layers":   layers,
	}}
	mb, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	if err := writeTarBytes(tw, "manifest.json", mb); err != nil {
		return err
	}
	return tw.Close()
}

func writeTarBytes(tw *tar.Writer, name string, data []byte) error {
	hdr := &tar.Header{
		Name:     name,
		Mode:     0o644,
		Size:     int64(len(data)),
		ModTime:  time.Now(),
		Typeflag: tar.TypeReg,
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	_, err := tw.Write(data)
	return err
}

// writeLayerEntry appends one uncompressed layer.tar to a save tar. Registry
// blobs are usually gzip-compressed, so they are decompressed on the fly (via
// a temp file, because tar headers need the size up front) and verified
// against the config's diff id.
func writeLayerEntry(tw *tar.Writer, name, blob, diffID string) error {
	tmp, err := os.CreateTemp("", "gocker-layer-*.tar")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	h := sha256.New()
	if err := copyUncompressed(tmp, blob, h); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if diffID != "" {
		got := "sha256:" + hex.EncodeToString(h.Sum(nil))
		if got != diffID {
			return fmt.Errorf("layer %s does not match its diff id: got %s, want %s", filepath.Base(blob), shortDigest(got), shortDigest(diffID))
		}
	}

	f, err := os.Open(tmpName)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	hdr := &tar.Header{
		Name:     name,
		Mode:     0o644,
		Size:     fi.Size(),
		ModTime:  fi.ModTime(),
		Typeflag: tar.TypeReg,
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	_, err = io.Copy(tw, f)
	return err
}

// copyUncompressed copies a layer blob to dst, transparently gunzipping it,
// and hashes the uncompressed bytes into h.
func copyUncompressed(dst io.Writer, blob string, h io.Writer) error {
	f, err := os.Open(longPath(blob))
	if err != nil {
		return err
	}
	defer f.Close()

	br := bufio.NewReader(f)
	magic, _ := br.Peek(2)
	var r io.Reader = br
	if len(magic) >= 2 && magic[0] == 0x1f && magic[1] == 0x8b {
		zr, err := gzip.NewReader(br)
		if err != nil {
			return err
		}
		defer zr.Close()
		r = zr
	}
	out := dst
	if h != nil {
		out = io.MultiWriter(dst, h)
	}
	_, err = io.Copy(out, r)
	return err
}

// rootfsLayerTar packs a directory into an uncompressed layer tar and returns
// its sha256 diff id. Windows-only file attributes are normalized so the
// result is a valid layer for a Linux image; paths in exec keep their
// executable bit, which the Windows filesystem cannot store itself.
func rootfsLayerTar(rootfs, dst string, exec map[string]bool) (string, int64, error) {
	f, err := os.Create(longPath(dst))
	if err != nil {
		return "", 0, err
	}
	defer f.Close()

	h := sha256.New()
	tw := tar.NewWriter(io.MultiWriter(f, h))
	var total int64

	err = filepath.WalkDir(rootfs, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(rootfs, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		rel = filepath.ToSlash(rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		mode := info.Mode()
		hdr := &tar.Header{
			Name:    rel,
			Mode:    int64(mode.Perm()),
			ModTime: info.ModTime(),
			Uid:     0,
			Gid:     0,
		}
		switch {
		case mode.IsDir():
			hdr.Name = rel + "/"
			hdr.Typeflag = tar.TypeDir
			hdr.Mode = 0o755
		case mode&os.ModeSymlink != 0:
			link, err := os.Readlink(p)
			if err != nil {
				return nil // unreadable link: drop it rather than fail the build
			}
			hdr.Typeflag = tar.TypeSymlink
			hdr.Linkname = filepath.ToSlash(link)
			hdr.Mode = 0o777
		case mode.IsRegular():
			hdr.Typeflag = tar.TypeReg
			hdr.Size = info.Size()
			hdr.Mode = 0o644
			if exec[rel] {
				hdr.Mode = 0o755
			}
		default:
			// Sockets, devices and other special files cannot exist in a
			// Windows workspace; skip them.
			return nil
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if hdr.Typeflag == tar.TypeReg {
			src, err := os.Open(longPath(p))
			if err != nil {
				return err
			}
			n, err := io.Copy(tw, src)
			src.Close()
			total += n
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return "", 0, err
	}
	if err := tw.Close(); err != nil {
		return "", 0, err
	}
	if err := f.Close(); err != nil {
		return "", 0, err
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), total, nil
}
