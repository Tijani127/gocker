package gocker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
)

// Container is the persisted state of one gocker-managed container. The
// container itself lives in the Docker Engine; this record is what makes
// `gocker ps`, `logs`, `stop` and `rm` find it again, and lets gocker ignore
// containers it did not create.
type Container struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	Image    string    `json:"image"`
	Cmd      []string  `json:"cmd"`
	Status   string    `json:"status"` // running | exited
	ExitCode int       `json:"exitCode"`
	Created  time.Time `json:"created"`
	Finished time.Time `json:"finished"`
	TTY      bool      `json:"tty,omitempty"`
}

// ContainerStatsResult holds the numbers `gocker stats` prints.
type ContainerStatsResult struct {
	MemoryCurrent int64
	MemoryMax     int64
	CPUPercent    float64
}

func stateDir(root string) string { return filepath.Join(root, "state") }

func statePath(root, id string) string {
	return filepath.Join(stateDir(root), id+".json")
}

// SaveContainer persists a container record.
func SaveContainer(root string, c *Container) error {
	if err := os.MkdirAll(stateDir(root), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	tmp := statePath(root, c.ID) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, statePath(root, c.ID))
}

// ListContainers returns gocker's containers, refreshing their status from the
// Engine API. Records whose container has disappeared (for example because it
// was started with --rm and exited) are dropped.
func ListContainers(ctx context.Context, cli *client.Client, root string, all bool) ([]*Container, error) {
	entries, err := os.ReadDir(stateDir(root))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	var out []*Container
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(stateDir(root), e.Name()))
		if err != nil {
			continue
		}
		var c Container
		if err := json.Unmarshal(raw, &c); err != nil {
			continue
		}
		if refreshContainer(ctx, cli, &c) {
			_ = os.Remove(statePath(root, c.ID))
			continue
		}
		_ = SaveContainer(root, &c)
		if !all && c.Status != "running" {
			continue
		}
		out = append(out, &c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.After(out[j].Created) })
	return out, nil
}

// refreshContainer updates c from the engine. It reports whether the
// container no longer exists.
func refreshContainer(ctx context.Context, cli *client.Client, c *Container) (gone bool) {
	if cli == nil {
		return false
	}
	info, err := cli.ContainerInspect(ctx, c.ID)
	if err != nil {
		return client.IsErrNotFound(err)
	}
	if info.State == nil {
		return false
	}
	if info.State.Running {
		c.Status = "running"
		c.ExitCode = -1
		return false
	}
	c.Status = "exited"
	c.ExitCode = info.State.ExitCode
	if t, err := time.Parse(time.RFC3339Nano, info.State.FinishedAt); err == nil && t.Year() > 1 {
		c.Finished = t.Local()
	}
	return false
}

// FindContainer resolves a full ID, an ID prefix or a container name.
func FindContainer(ctx context.Context, cli *client.Client, root, target string) (*Container, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		return nil, fmt.Errorf("no container specified")
	}
	list, err := ListContainers(ctx, cli, root, true)
	if err != nil {
		return nil, err
	}
	for _, c := range list {
		if c.ID == target || c.Name == target || strings.HasPrefix(c.ID, target) {
			return c, nil
		}
	}
	return nil, fmt.Errorf("no container matching %q", target)
}

// StopContainer asks the engine to stop a container, giving it timeout seconds
// before it is killed.
func StopContainer(ctx context.Context, cli *client.Client, root, target string, timeout time.Duration) error {
	c, err := FindContainer(ctx, cli, root, target)
	if err != nil {
		return err
	}
	if c.Status != "running" {
		return fmt.Errorf("container %s is not running", shortID(c.ID))
	}
	secs := int(timeout.Seconds())
	if secs < 0 {
		secs = 0
	}
	if err := cli.ContainerStop(ctx, c.ID, container.StopOptions{Timeout: &secs}); err != nil {
		return err
	}
	refreshContainer(ctx, cli, c)
	_ = SaveContainer(root, c)
	return nil
}

// RemoveContainer deletes a container and its state record.
func RemoveContainer(ctx context.Context, cli *client.Client, root, target string, force bool) error {
	c, err := FindContainer(ctx, cli, root, target)
	if err != nil {
		return err
	}
	if c.Status == "running" && !force {
		return fmt.Errorf("container %s is running (use -f to force)", shortID(c.ID))
	}
	err = cli.ContainerRemove(ctx, c.ID, container.RemoveOptions{Force: force, RemoveVolumes: true})
	if err != nil && !client.IsErrNotFound(err) {
		return err
	}
	_ = os.Remove(statePath(root, c.ID))
	return nil
}

// ContainerLogs streams a container's stdout/stderr through the Engine API.
func ContainerLogs(ctx context.Context, cli *client.Client, root, target string, follow bool, tail string, out io.Writer) error {
	c, err := FindContainer(ctx, cli, root, target)
	if err != nil {
		return err
	}
	rc, err := cli.ContainerLogs(ctx, c.ID, container.LogsOptions{
		ShowStdout: true,
		ShowStderr: true,
		Follow:     follow,
		Tail:       tail,
	})
	if err != nil {
		return err
	}
	defer rc.Close()
	if c.TTY {
		_, err = io.Copy(out, rc)
		return err
	}
	_, err = stdcopy.StdCopy(out, out, rc)
	return err
}

// ContainerStats reads two samples from the engine so CPU usage is a real
// percentage rather than a cumulative counter.
func ContainerStats(ctx context.Context, cli *client.Client, root, target string) (*Container, *ContainerStatsResult, error) {
	c, err := FindContainer(ctx, cli, root, target)
	if err != nil {
		return nil, nil, err
	}
	if c.Status != "running" {
		return c, nil, fmt.Errorf("container %s is not running", shortID(c.ID))
	}
	rc, err := cli.ContainerStats(ctx, c.ID, true)
	if err != nil {
		return c, nil, err
	}
	defer rc.Body.Close()

	dec := json.NewDecoder(rc.Body)
	var prev, cur container.StatsResponse
	if err := dec.Decode(&prev); err != nil {
		return c, nil, fmt.Errorf("read stats: %w", err)
	}
	if err := dec.Decode(&cur); err != nil {
		cur = prev
	}
	return c, statsResult(prev, cur), nil
}

func statsResult(prev, cur container.StatsResponse) *ContainerStatsResult {
	res := &ContainerStatsResult{
		MemoryCurrent: int64(cur.MemoryStats.Usage),
		MemoryMax:     int64(cur.MemoryStats.Limit),
	}
	// Page cache is not really used memory; Docker CLI subtracts it too.
	for _, key := range []string{"inactive_file", "cache", "total_inactive_file"} {
		if cache, ok := cur.MemoryStats.Stats[key]; ok && int64(cache) < res.MemoryCurrent {
			res.MemoryCurrent -= int64(cache)
			break
		}
	}

	prevSys := float64(prev.CPUStats.SystemUsage)
	prevCPU := float64(prev.CPUStats.CPUUsage.TotalUsage)
	if cur.PreCPUStats.SystemUsage != 0 {
		prevSys = float64(cur.PreCPUStats.SystemUsage)
		prevCPU = float64(cur.PreCPUStats.CPUUsage.TotalUsage)
	}
	sysDelta := float64(cur.CPUStats.SystemUsage) - prevSys
	cpuDelta := float64(cur.CPUStats.CPUUsage.TotalUsage) - prevCPU
	cpus := float64(cur.CPUStats.OnlineCPUs)
	if cpus == 0 {
		cpus = float64(len(cur.CPUStats.CPUUsage.PercpuUsage))
	}
	if sysDelta > 0 && cpuDelta > 0 && cpus > 0 {
		res.CPUPercent = cpuDelta / sysDelta * cpus * 100
	}
	return res
}
