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

// PullTarget is a deduplicated image to pull before restarting affected systemd
// units.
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

// DiscoverResult holds the deduplicated registry pull targets, any
// local-policy auto-update containers, and non-fatal discovery warnings.
type DiscoverResult struct {
	Targets         []PullTarget
	LocalContainers []ContainerInfo
	Warnings        []string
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

	type targetGroup struct {
		target         PullTarget
		explicitLabels []string
	}

	byImage := make(map[string]*targetGroup)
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

		g, ok := byImage[c.Image]
		if !ok {
			g = &targetGroup{
				target: PullTarget{
					Image: c.Image,
				},
			}
			byImage[c.Image] = g
		}
		if v, ok := c.Labels[labelAutoUpdateAuthfile]; ok && v != "" {
			g.explicitLabels = append(g.explicitLabels, v)
		}
		g.target.Containers = append(g.target.Containers, info)
	}

	res.Targets = make([]PullTarget, 0, len(byImage))
	for image, g := range byImage {
		t := g.target
		if len(g.explicitLabels) > 0 {
			slices.Sort(g.explicitLabels)
			unique := slices.Compact(g.explicitLabels)
			t.Authfile = unique[0]
			if len(unique) > 1 {
				res.Warnings = append(res.Warnings, fmt.Sprintf(
					"warning: conflicting %s labels for %s: using %s (ignoring %s)",
					labelAutoUpdateAuthfile, image, unique[0], strings.Join(unique[1:], ", "),
				))
			}
		} else {
			t.Authfile = defaultAuthfile
		}
		slices.SortFunc(t.Containers, func(a, b ContainerInfo) int {
			return strings.Compare(a.Name, b.Name)
		})
		t.DisplayName = formatDisplayName(t.Containers, t.Image)
		res.Targets = append(res.Targets, t)
	}
	slices.Sort(res.Warnings)

	nameCounts := make(map[string]int)
	for _, t := range res.Targets {
		if len(t.Containers) > 1 {
			nameCounts[t.DisplayName]++
		}
	}
	for i := range res.Targets {
		if len(res.Targets[i].Containers) > 1 && nameCounts[res.Targets[i].DisplayName] > 1 {
			res.Targets[i].DisplayName = res.Targets[i].Image
		}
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
	if len(containers) == 1 {
		return containers[0].Name
	}
	return shortImageName(image)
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
