package main

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
)

const (
	labelAutoUpdate         = "io.containers.autoupdate"
	labelAutoUpdateAuthfile = "io.containers.autoupdate.authfile"
	labelSystemdUnit        = "PODMAN_SYSTEMD_UNIT"
)

// listContainer matches the JSON fields emitted by `podman ps --format json`
// (pkg/domain/entities/types/container_ps.go: ListContainer).
type listContainer struct {
	ID      string            `json:"Id"`
	Image   string            `json:"Image"`
	ImageID string            `json:"ImageID"`
	Labels  map[string]string `json:"Labels"`
	Names   []string          `json:"Names"`
}

// ContainerInfo holds the metadata needed to restart and roll back a container's
// systemd unit after its image is updated.
type ContainerInfo struct {
	ID      string
	Name    string
	Unit    string
	Image   string
	ImageID string
	Policy  string
}

// PullTarget is a deduplicated (image, authfile) pair to pull before restarting
// affected systemd units.
type PullTarget struct {
	Image       string
	Authfile    string
	Containers  []ContainerInfo
	DisplayName string
}

// HasSameImageID reports whether every container in this target is currently
// running the given image ID.
func (t PullTarget) HasSameImageID(imageID string) bool {
	norm := normalizeImageID(imageID)
	if norm == "" || len(t.Containers) == 0 {
		return false
	}
	for _, c := range t.Containers {
		if normalizeImageID(c.ImageID) != norm {
			return false
		}
	}
	return true
}

// DiscoverResult holds the deduplicated registry pull targets and any
// local-policy auto-update containers.
type DiscoverResult struct {
	Targets         []PullTarget
	LocalContainers []ContainerInfo
}

// Discover inspects running containers via `podman ps` and builds the
// deduplicated list of registry auto-update images, mirroring Podman's
// pkg/autoupdate.assembleTasks filtering rules.
func Discover(ctx context.Context, podmanBin, defaultAuthfile string) (DiscoverResult, error) {
	cmd := exec.CommandContext(ctx, podmanBin, "ps", "--filter", "label="+labelAutoUpdate, "--format", "json")
	out, err := cmd.Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return DiscoverResult{}, fmt.Errorf("podman ps failed: %s", strings.TrimSpace(string(ee.Stderr)))
		}
		return DiscoverResult{}, fmt.Errorf("podman ps failed: %w", err)
	}
	return parseContainers(out, defaultAuthfile)
}

func parseContainers(data []byte, defaultAuthfile string) (DiscoverResult, error) {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		return DiscoverResult{}, nil
	}

	var containers []listContainer
	if err := json.Unmarshal(data, &containers); err != nil {
		return DiscoverResult{}, fmt.Errorf("parsing podman ps json: %w", err)
	}

	if defaultAuthfile == "" {
		defaultAuthfile = os.Getenv("REGISTRY_AUTH_FILE")
	}

	type targetKey struct {
		image    string
		authfile string
	}

	byKey := make(map[targetKey]*PullTarget)
	var res DiscoverResult

	for _, c := range containers {
		unit := strings.TrimSpace(c.Labels[labelSystemdUnit])
		if unit == "" || c.Image == "" {
			continue
		}

		name := shortImageName(c.Image)
		if len(c.Names) > 0 && c.Names[0] != "" {
			name = c.Names[0]
		}

		info := ContainerInfo{
			ID:      c.ID,
			Name:    name,
			Unit:    unit,
			Image:   c.Image,
			ImageID: normalizeImageID(c.ImageID),
		}

		policy := strings.TrimSpace(c.Labels[labelAutoUpdate])
		switch policy {
		case "local":
			info.Policy = "local"
			res.LocalContainers = append(res.LocalContainers, info)
			continue
		case "registry":
			info.Policy = "registry"
		default:
			continue
		}

		authfile := defaultAuthfile
		if v, ok := c.Labels[labelAutoUpdateAuthfile]; ok && v != "" {
			authfile = v
		}

		key := targetKey{image: c.Image, authfile: authfile}
		t, ok := byKey[key]
		if !ok {
			t = &PullTarget{
				Image:    c.Image,
				Authfile: authfile,
			}
			byKey[key] = t
		}
		t.Containers = append(t.Containers, info)
	}

	res.Targets = make([]PullTarget, 0, len(byKey))
	for _, t := range byKey {
		slices.SortFunc(t.Containers, func(a, b ContainerInfo) int {
			return strings.Compare(a.Name, b.Name)
		})
		t.DisplayName = formatDisplayName(t.Containers, t.Image)
		res.Targets = append(res.Targets, *t)
	}

	slices.SortFunc(res.Targets, func(a, b PullTarget) int {
		if c := strings.Compare(a.DisplayName, b.DisplayName); c != 0 {
			return c
		}
		return strings.Compare(a.Image, b.Image)
	})

	return res, nil
}

func formatDisplayName(containers []ContainerInfo, image string) string {
	if len(containers) == 0 {
		return shortImageName(image)
	}
	if len(containers) == 1 {
		return containers[0].Name
	}
	return fmt.Sprintf("%s (+%d)", containers[0].Name, len(containers)-1)
}

func shortImageName(image string) string {
	if i := strings.LastIndex(image, "/"); i >= 0 && i+1 < len(image) {
		return image[i+1:]
	}
	return image
}

func normalizeImageID(id string) string {
	return strings.TrimPrefix(strings.TrimSpace(id), "sha256:")
}
