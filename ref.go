package gocker

import (
	"fmt"
	"path/filepath"
	"strings"
)

// Ref is a parsed image reference, e.g. docker.io/library/alpine:latest.
type Ref struct {
	Registry string
	Repo     string
	Tag      string
}

// ParseRef parses "alpine", "alpine:3.20", "ghcr.io/foo/bar:v1", ...
func ParseRef(s string) (Ref, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return Ref{}, fmt.Errorf("empty image reference")
	}

	name, tag := s, "latest"
	if i := strings.LastIndex(s, ":"); i > strings.LastIndex(s, "/") {
		name, tag = s[:i], s[i+1:]
	}
	if name == "" || tag == "" {
		return Ref{}, fmt.Errorf("invalid image reference %q", s)
	}

	registry, repo := "docker.io", name
	if i := strings.Index(name, "/"); i >= 0 {
		first := name[:i]
		if strings.ContainsAny(first, ".:") || first == "localhost" {
			registry, repo = first, name[i+1:]
		}
	}
	if registry == "docker.io" && !strings.Contains(repo, "/") {
		repo = "library/" + repo
	}
	if repo == "" {
		return Ref{}, fmt.Errorf("invalid image reference %q", s)
	}

	return Ref{Registry: registry, Repo: repo, Tag: tag}, nil
}

func (r Ref) String() string { return r.Registry + "/" + r.Repo + ":" + r.Tag }

// Host returns the actual registry endpoint. Docker Hub lives at registry-1.docker.io.
func (r Ref) Host() string {
	if r.Registry == "docker.io" || r.Registry == "index.docker.io" {
		return "registry-1.docker.io"
	}
	return r.Registry
}

// Dir is where the image's rootfs and metadata live.
func (r Ref) Dir(root string) string {
	return filepath.Join(root, "images", r.Registry, filepath.FromSlash(r.Repo), r.Tag)
}

// EngineTag is the tag we hand to the Docker Engine. Docker Hub's implicit
// library/ namespace is dropped so the user-facing "alpine:latest" works.
func (r Ref) EngineTag() string {
	if r.Registry == "docker.io" {
		repo := strings.TrimPrefix(r.Repo, "library/")
		return repo + ":" + r.Tag
	}
	return r.Registry + "/" + r.Repo + ":" + r.Tag
}
