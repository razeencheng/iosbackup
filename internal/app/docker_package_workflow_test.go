package app

import (
	"regexp"
	"strings"
	"testing"
)

func TestDockerPackageTestWorkflowIsManualAndNonPublishing(t *testing.T) {
	workflow := readRepoFile(t, ".github/workflows/docker-package-test.yml")

	if got := topLevelSection(t, workflow, "on"); got != "on:\n  workflow_dispatch:" {
		t.Fatalf("Docker package test must be manual-only, got:\n%s", got)
	}
	if got := topLevelSection(t, workflow, "permissions"); got != "permissions:\n  contents: read" {
		t.Fatalf("Docker package test must have read-only contents permission, got:\n%s", got)
	}

	assertPinnedUses(t, workflow, map[string]string{
		"actions/checkout":           "3d3c42e5aac5ba805825da76410c181273ba90b1",
		"docker/build-push-action":   "c3c9e263c25d99ce0380d002d59b67737d91b0dc",
		"docker/setup-buildx-action": "f87e5991a6d7451dcb8d9637bfbc97413f497069",
	})

	for _, forbidden := range []string{
		"docker/login-action", "docker/setup-qemu-action", "tonistiigi/binfmt",
		"actions/upload-artifact", "softprops/action-gh-release",
		"packages: write", "contents: write", "id-token: write", "ghcr.io/", "push=true",
	} {
		if strings.Contains(workflow, forbidden) {
			t.Fatalf("non-publishing Docker package test contains %q", forbidden)
		}
	}
	if regexp.MustCompile(`(?m)^\s*push:\s*true\s*$`).MatchString(workflow) {
		t.Fatal("Docker package test must never push an image")
	}

	jobs := parseWorkflowJobs(t, workflow)
	wantJobs := []struct {
		name     string
		runsOn   string
		platform string
		slug     string
	}{
		{name: "package_amd64", runsOn: "ubuntu-24.04", platform: "linux/amd64", slug: "linux-amd64"},
		{name: "package_arm64", runsOn: "ubuntu-24.04-arm", platform: "linux/arm64", slug: "linux-arm64"},
	}
	if len(jobs) != len(wantJobs) {
		t.Fatalf("Docker package test job count: got %d, want %d", len(jobs), len(wantJobs))
	}
	steps := parseNamedWorkflowSteps(t, workflow)
	for i, want := range wantJobs {
		job := jobs[i]
		if job.name != want.name {
			t.Fatalf("job %d: got %q, want %q", i+1, job.name, want.name)
		}
		if got := jobScalar(t, job, "runs-on"); got != want.runsOn {
			t.Fatalf("job %q runs-on: got %q, want %q", job.name, got, want.runsOn)
		}
		if got := jobScalar(t, job, "timeout-minutes"); got != "90" {
			t.Fatalf("job %q timeout: got %q, want 90", job.name, got)
		}
		assertStepOrder(t, job.steps, []string{
			"Checkout source for " + want.platform,
			"Load validated release metadata for " + want.platform,
			"Set up Docker Buildx for " + want.platform,
			"Validate local-reader tools in " + want.platform + " runtime",
			"Build " + want.platform + " OCI package",
			"Verify ephemeral " + want.platform + " OCI package",
		})
		build := namedStep(t, steps, "Build "+want.platform+" OCI package")
		for _, required := range []string{
			"platforms: " + want.platform,
			"push: false",
			"pull: true",
			"provenance: false",
			"sbom: false",
			"outputs: type=oci,dest=${{ runner.temp }}/iosbackup-" + want.slug + ".oci.tar",
		} {
			if !hasActiveLine(build, required) {
				t.Errorf("%s Docker package build is missing %q", want.platform, required)
			}
		}
		verify := namedStep(t, steps, "Verify ephemeral "+want.platform+" OCI package")
		for _, required := range []string{
			`archive="$RUNNER_TEMP/iosbackup-` + want.slug + `.oci.tar"`,
			`test -s "$archive"`,
			`tar -xOf "$archive" index.json | jq -e '.schemaVersion == 2 and (.manifests | length > 0)' >/dev/null`,
		} {
			if !hasActiveLine(verify, required) {
				t.Errorf("%s OCI package verification is missing %q", want.platform, required)
			}
		}
	}
}
