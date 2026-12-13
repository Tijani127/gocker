package gocker

import (
	"fmt"
	"io"
	"path/filepath"
)

// resolveImageRootfs loads an image from the local store, pulling it first if
// it is missing.
func resolveImageRootfs(root string, ref Ref, out io.Writer) (*ImageMeta, string, error) {
	rootfs := filepath.Join(ref.Dir(root), "rootfs")
	if m, err := LoadImage(root, ref); err == nil && dirExists(rootfs) {
		return m, rootfs, nil
	}
	fmt.Fprintf(out, "Image %s not found locally, pulling...\n", ref)
	m, err := Pull(ref.String(), out)
	if err != nil {
		return nil, "", err
	}
	return m, filepath.Join(ref.Dir(root), "rootfs"), nil
}
