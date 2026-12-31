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

	// Sorted by DisplayName: "app" then "nginx:latest"
	if res.Targets[0].DisplayName != "app" || res.Targets[0].Authfile != "/etc/auth.json" {
		t.Errorf("unexpected target[0]: %+v", res.Targets[0])
	}
	if res.Targets[1].DisplayName != "nginx:latest" || res.Targets[1].Authfile != "/default/auth.json" {
		t.Errorf("unexpected target[1]: %+v", res.Targets[1])
	}
	if len(res.Targets[1].Containers) != 2 {
		t.Errorf("expected 2 containers grouped under nginx, got %v", res.Targets[1].Containers)
	}
	if len(res.Warnings) != 0 {
		t.Errorf("expected no warnings, got %v", res.Warnings)
	}

	t.Run("disambiguates colliding short image names across shared targets", func(t *testing.T) {
		colliding := `[
			{"Id":"1","Image":"docker.io/library/caddy:2","ImageID":"a","Names":["caddy-a"],"Labels":{"io.containers.autoupdate":"registry","PODMAN_SYSTEMD_UNIT":"caddy-a.service"}},
			{"Id":"2","Image":"docker.io/library/caddy:2","ImageID":"a","Names":["caddy-b"],"Labels":{"io.containers.autoupdate":"registry","PODMAN_SYSTEMD_UNIT":"caddy-b.service"}},
			{"Id":"3","Image":"ghcr.io/org/caddy:2","ImageID":"b","Names":["caddy-c"],"Labels":{"io.containers.autoupdate":"registry","PODMAN_SYSTEMD_UNIT":"caddy-c.service"}},
			{"Id":"4","Image":"ghcr.io/org/caddy:2","ImageID":"b","Names":["caddy-d"],"Labels":{"io.containers.autoupdate":"registry","PODMAN_SYSTEMD_UNIT":"caddy-d.service"}}
		]`
		got, err := parseContainers([]byte(colliding), "")
		if err != nil {
			t.Fatalf("parseContainers failed: %v", err)
		}
		if len(got.Targets) != 2 {
			t.Fatalf("expected 2 targets, got %d: %+v", len(got.Targets), got.Targets)
		}
		if got.Targets[0].DisplayName != "docker.io/library/caddy:2" {
			t.Errorf("target[0].DisplayName = %q, want docker.io/library/caddy:2", got.Targets[0].DisplayName)
		}
		if got.Targets[1].DisplayName != "ghcr.io/org/caddy:2" {
			t.Errorf("target[1].DisplayName = %q, want ghcr.io/org/caddy:2", got.Targets[1].DisplayName)
		}
	})

	t.Run("explicit authfile label overrides defaultAuthfile without warning", func(t *testing.T) {
		mixed := `[
			{"Id":"1","Image":"ghcr.io/org/app:latest","ImageID":"a","Names":["app-a"],"Labels":{"io.containers.autoupdate":"registry","PODMAN_SYSTEMD_UNIT":"app-a.service"}},
			{"Id":"2","Image":"ghcr.io/org/app:latest","ImageID":"a","Names":["app-b"],"Labels":{"io.containers.autoupdate":"registry","io.containers.autoupdate.authfile":"/run/secrets/app.json","PODMAN_SYSTEMD_UNIT":"app-b.service"}}
		]`
		got, err := parseContainers([]byte(mixed), "/etc/containers/auth.json")
		if err != nil {
			t.Fatalf("parseContainers failed: %v", err)
		}
		if len(got.Targets) != 1 {
			t.Fatalf("expected 1 merged target, got %d: %+v", len(got.Targets), got.Targets)
		}
		if got.Targets[0].Authfile != "/run/secrets/app.json" {
			t.Errorf("Authfile = %q, want /run/secrets/app.json", got.Targets[0].Authfile)
		}
		if len(got.Targets[0].Containers) != 2 {
			t.Errorf("expected 2 containers, got %+v", got.Targets[0].Containers)
		}
		if len(got.Warnings) != 0 {
			t.Errorf("expected no warnings, got %v", got.Warnings)
		}
	})

	t.Run("conflicting explicit authfile labels pick lexicographically first and warn", func(t *testing.T) {
		conflicting := `[
			{"Id":"1","Image":"ghcr.io/org/app:latest","ImageID":"a","Names":["app-b"],"Labels":{"io.containers.autoupdate":"registry","io.containers.autoupdate.authfile":"/z/auth.json","PODMAN_SYSTEMD_UNIT":"app-b.service"}},
			{"Id":"2","Image":"ghcr.io/org/app:latest","ImageID":"a","Names":["app-a"],"Labels":{"io.containers.autoupdate":"registry","io.containers.autoupdate.authfile":"/a/auth.json","PODMAN_SYSTEMD_UNIT":"app-a.service"}},
			{"Id":"3","Image":"ghcr.io/org/app:latest","ImageID":"a","Names":["app-c"],"Labels":{"io.containers.autoupdate":"registry","io.containers.autoupdate.authfile":"/z/auth.json","PODMAN_SYSTEMD_UNIT":"app-c.service"}}
		]`
		got, err := parseContainers([]byte(conflicting), "/default/auth.json")
		if err != nil {
			t.Fatalf("parseContainers failed: %v", err)
		}
		if len(got.Targets) != 1 {
			t.Fatalf("expected 1 merged target, got %d: %+v", len(got.Targets), got.Targets)
		}
		if got.Targets[0].Authfile != "/a/auth.json" {
			t.Errorf("Authfile = %q, want /a/auth.json", got.Targets[0].Authfile)
		}
		wantWarn := "warning: conflicting io.containers.autoupdate.authfile labels for ghcr.io/org/app:latest: using /a/auth.json (ignoring /z/auth.json)"
		if len(got.Warnings) != 1 || got.Warnings[0] != wantWarn {
			t.Fatalf("Warnings = %v, want [%q]", got.Warnings, wantWarn)
		}
	})
}
