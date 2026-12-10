package main

import (
	"testing"
)

func TestParseContainers(t *testing.T) {
	raw := `[
		{
			"Id": "111",
			"Image": "docker.io/library/nginx:latest",
			"ImageID": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			"Names": ["web-a"],
			"Labels": {
				"io.containers.autoupdate": "registry",
				"PODMAN_SYSTEMD_UNIT": "web-a.service"
			}
		},
		{
			"Id": "222",
			"Image": "docker.io/library/nginx:latest",
			"ImageID": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			"Names": ["web-b"],
			"Labels": {
				"io.containers.autoupdate": "registry",
				"PODMAN_SYSTEMD_UNIT": "web-b.service"
			}
		},
		{
			"Id": "333",
			"Image": "ghcr.io/org/app:stable",
			"ImageID": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
			"Names": ["app"],
			"Labels": {
				"io.containers.autoupdate": "registry",
				"io.containers.autoupdate.authfile": "/etc/auth.json",
				"PODMAN_SYSTEMD_UNIT": "app.service"
			}
		},
		{
			"Id": "444",
			"Image": "localhost/custom:latest",
			"ImageID": "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc",
			"Names": ["local-svc"],
			"Labels": {
				"io.containers.autoupdate": "local",
				"PODMAN_SYSTEMD_UNIT": "local.service"
			}
		},
		{
			"Id": "555",
			"Image": "docker.io/library/redis:latest",
			"ImageID": "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd",
			"Names": ["no-systemd"],
			"Labels": {
				"io.containers.autoupdate": "registry"
			}
		}
	]`

	res, err := parseContainers([]byte(raw), "/default/auth.json")
	if err != nil {
		t.Fatalf("parseContainers failed: %v", err)
	}
	if len(res.LocalContainers) != 1 || res.LocalContainers[0].Unit != "local.service" {
		t.Fatalf("expected 1 local container, got %+v", res.LocalContainers)
	}
	if len(res.Targets) != 2 {
		t.Fatalf("expected 2 deduplicated targets, got %d: %+v", len(res.Targets), res.Targets)
	}

	// Sorted by DisplayName: "app" then "web-a (+1)"
	if res.Targets[0].DisplayName != "app" || res.Targets[0].Authfile != "/etc/auth.json" {
		t.Errorf("unexpected target[0]: %+v", res.Targets[0])
	}
	if res.Targets[1].DisplayName != "web-a (+1)" || res.Targets[1].Authfile != "/default/auth.json" {
		t.Errorf("unexpected target[1]: %+v", res.Targets[1])
	}
	if len(res.Targets[1].Containers) != 2 {
		t.Errorf("expected 2 containers grouped under nginx, got %v", res.Targets[1].Containers)
	}
}
