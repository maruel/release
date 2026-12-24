package main

import (
	"testing"

	"go.yaml.in/yaml/v4"
)

func TestReleaseWorkflow(t *testing.T) {
	t.Parallel()

	t.Run("requireCI", func(t *testing.T) {
		t.Parallel()

		for _, tc := range []struct{ name, jobs, want string }{
			{"pinned by repository", "  release:\n    uses: maruel/release/.github/workflows/release.yml@0123abcd\n    with:\n      require-ci: test.yml\n", "test.yml"},
			{"local path in this repository", "  release:\n    uses: ./.github/workflows/release.yml\n    with:\n      require-ci: ci.yml\n", "ci.yml"},
			{"another reusable workflow", "  release:\n    uses: example/tools/.github/workflows/release.yml@v1\n    with:\n      require-ci: ci.yml\n", ""},
			{"after a job running steps", "  lint:\n    runs-on: ubuntu-latest\n  release:\n    uses: maruel/release/.github/workflows/release.yml@v1.0.0\n    with:\n      require-ci: ci.yml\n", "ci.yml"},
		} {
			var w releaseWorkflow
			if err := yaml.Load([]byte("on:\n  workflow_dispatch:\njobs:\n"+tc.jobs), &w); err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			if got := w.requireCI(); got != tc.want {
				t.Fatalf("%s: got %q, want %q", tc.name, got, tc.want)
			}
		}
	})
	t.Run("checkInputs", func(t *testing.T) {
		t.Parallel()

		var w releaseWorkflow
		if err := yaml.Load([]byte("on:\n  workflow_dispatch:\n    inputs:\n      version:\n"), &w); err != nil {
			t.Fatal(err)
		}
		const want = `.github/workflows/release-start.yml on trunk must declare the workflow_dispatch inputs "allow-cancelled", "branch"; add them as shown in https://github.com/maruel/release#adopt-the-release-workflow`
		if err := w.checkInputs("trunk", map[string]string{"version": "v1.0.0", "branch": "fix", "allow-cancelled": "true"}); err == nil || err.Error() != want {
			t.Fatalf("got %v, want %s", err, want)
		}
	})
}
