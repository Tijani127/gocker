package gocker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/client"
)

// defaultEngineHost is the named pipe Docker Desktop exposes on Windows.
const defaultEngineHost = "npipe:////./pipe/docker_engine"

// engineContext returns the context used for Engine API calls. It is a plain
// background context: individual calls have their own (short) deadlines where
// that matters, and stopping a container can legitimately take seconds.
func engineContext() (context.Context, context.CancelFunc) {
	return context.WithCancel(context.Background())
}

// engineHost resolves where the Docker Engine listens:
// DOCKER_HOST, else the active docker CLI context, else the default pipe.
func engineHost() (string, error) {
	if h := strings.TrimSpace(os.Getenv("DOCKER_HOST")); h != "" {
		return h, nil
	}
	if h := dockerContextHost(); h != "" {
		return h, nil
	}
	return defaultEngineHost, nil
}

// dockerContextHost returns the endpoint of the active docker CLI context, as
// stored in ~/.docker. DOCKER_CONTEXT wins over currentContext, like the CLI.
func dockerContextHost() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	base := filepath.Join(home, ".docker")

	name := strings.TrimSpace(os.Getenv("DOCKER_CONTEXT"))
	if name == "" {
		raw, err := os.ReadFile(filepath.Join(base, "config.json"))
		if err != nil {
			return ""
		}
		var cfg struct {
			CurrentContext string `json:"currentContext"`
		}
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return ""
		}
		name = cfg.CurrentContext
	}
	if name == "" || name == "default" {
		return ""
	}

	sum := sha256.Sum256([]byte(name))
	metaPath := filepath.Join(base, "contexts", "meta", hex.EncodeToString(sum[:]), "meta.json")
	raw, err := os.ReadFile(metaPath)
	if err != nil {
		return ""
	}
	var meta struct {
		Name      string `json:"Name"`
		Endpoints map[string]struct {
			Host string `json:"Host"`
		} `json:"Endpoints"`
	}
	if err := json.Unmarshal(raw, &meta); err != nil {
		return ""
	}
	return strings.TrimSpace(meta.Endpoints["docker"].Host)
}

// newEngineClient builds a client for host without contacting the engine.
func newEngineClient(host string) (*client.Client, error) {
	return client.NewClientWithOpts(
		client.WithHost(host),
		client.WithAPIVersionNegotiation(),
	)
}

// engineClient connects to the engine, checks that it answers, and insists on
// a Linux container engine (the only kind that can run the images gocker
// stores). The returned client must be closed by the caller.
func engineClient(ctx context.Context) (*client.Client, error) {
	host, err := engineHost()
	if err != nil {
		return nil, err
	}
	cli, err := newEngineClient(host)
	if err != nil {
		return nil, fmt.Errorf("cannot create a Docker Engine client for %s: %w", host, err)
	}

	pingCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	if _, err := cli.Ping(pingCtx); err != nil {
		cli.Close()
		return nil, fmt.Errorf("cannot reach the Docker Engine at %s: %v\nStart Docker Desktop (or set DOCKER_HOST) and try again", host, err)
	}
	info, err := cli.Info(pingCtx)
	if err != nil {
		cli.Close()
		return nil, fmt.Errorf("the Docker Engine at %s answered ping but not /info: %w", host, err)
	}
	if info.OSType != "" && !strings.EqualFold(info.OSType, "linux") {
		cli.Close()
		return nil, fmt.Errorf("the Docker Engine at %s runs %s containers; gocker needs the Linux engine (switch Docker Desktop to Linux containers)", host, info.OSType)
	}
	return cli, nil
}

// DialEngine connects to the Docker Engine and verifies it is usable. It is
// the entry point the CLI uses for ps/stats/stop/rm/logs.
func DialEngine(ctx context.Context) (*client.Client, error) {
	return engineClient(ctx)
}

// ensureEngineImage makes sure the engine knows the image under the tag we use
// for it, loading a docker-save tar built from the local store when needed.
func ensureEngineImage(ctx context.Context, cli *client.Client, root string, ref Ref, meta *ImageMeta) error {
	tag := ref.EngineTag()
	if _, err := cli.ImageInspect(ctx, tag); err == nil {
		return nil
	}

	doc, cfgJSON, err := readStoredConfig(ref.Dir(root))
	if err != nil {
		return fmt.Errorf("read image %s: %w", ref, err)
	}
	blobs, diffIDs, err := imageLayerBlobs(root, ref, meta)
	if err != nil {
		return err
	}
	if len(diffIDs) != len(doc.RootFS.DiffIDs) {
		return fmt.Errorf("image %s has %d layers but its config lists %d", ref, len(diffIDs), len(doc.RootFS.DiffIDs))
	}
	if err := imageLoadTar(ctx, cli, tag, cfgJSON, blobs, diffIDs); err != nil {
		return err
	}
	if _, err := cli.ImageInspect(ctx, tag); err != nil {
		return fmt.Errorf("the engine accepted the upload but still does not see image %s: %w", tag, err)
	}
	return nil
}

// imageLoadTar writes a save tar into a temp file and uploads it with
// ImageLoad. A temp file (rather than a pipe) keeps the request retryable and
// lets the engine report progress cleanly.
func imageLoadTar(ctx context.Context, cli *client.Client, tag string, cfgJSON []byte, blobs, diffIDs []string) error {
	f, err := os.CreateTemp("", "gocker-load-*.tar")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	defer f.Close()

	if err := writeSaveTar(f, cfgJSON, tag, blobs, diffIDs); err != nil {
		return fmt.Errorf("build save tar for %s: %w", tag, err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}

	rc, err := cli.ImageLoad(ctx, f, client.ImageLoadWithQuiet(true))
	if err != nil {
		return fmt.Errorf("load image %s into the engine: %w", tag, err)
	}
	defer rc.Body.Close()

	body, err := io.ReadAll(io.LimitReader(rc.Body, 64<<10))
	if err != nil {
		return fmt.Errorf("read engine response while loading %s: %w", tag, err)
	}
	if msg := engineStreamError(body); msg != "" {
		return fmt.Errorf("load image %s into the engine: %s", tag, msg)
	}
	return nil
}

// engineStreamError pulls an "error" message out of one of the engine's
// newline-delimited JSON progress streams, if there is one.
func engineStreamError(body []byte) string {
	for _, line := range strings.Split(string(body), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var rec struct {
			Error       string `json:"error"`
			ErrorDetail struct {
				Message string `json:"message"`
			} `json:"errorDetail"`
		}
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			continue
		}
		if rec.Error != "" {
			return rec.Error
		}
		if rec.ErrorDetail.Message != "" {
			return rec.ErrorDetail.Message
		}
	}
	return ""
}

// engineRemoveImage drops a tag from the engine, tolerating "no such image".
func engineRemoveImage(ctx context.Context, cli *client.Client, tag string, force bool) error {
	_, err := cli.ImageRemove(ctx, tag, image.RemoveOptions{Force: force, PruneChildren: true})
	if err != nil && !client.IsErrNotFound(err) {
		return err
	}
	return nil
}

// engineImageSave streams an image out of the engine as a save tar.
func engineImageSave(ctx context.Context, cli *client.Client, tag string) (io.ReadCloser, error) {
	return cli.ImageSave(ctx, []string{tag})
}

// engineOSError explains that an image cannot be used because its OS is not
// what the engine runs. It is used by both run and build.
func engineOSError(imageName, osName string) error {
	return fmt.Errorf("image %s is a %s image; the Docker Engine here runs linux containers, so gocker cannot use it", imageName, osName)
}

// containerTimeout is used for one-shot engine operations that should not hang
// forever on a wedged daemon.
func containerTimeout() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 2*time.Minute)
}
