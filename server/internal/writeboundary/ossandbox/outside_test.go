package ossandbox

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestOutsideCommandGivesTheWrapperItsOwnHomeAndPath(t *testing.T) {
	home := t.TempDir()
	bin := filepath.Join(home, "personad")
	prefix, err := OutsidePrefix(bin, home, "/node/bin", []string{"/node/wrapper", "limits"})
	if err != nil || len(prefix) != 5 || !slices.Equal([]string{prefix[0], prefix[1], prefix[2], prefix[4]}, []string{bin, Command, outsideFlag, "--"}) {
		t.Fatalf("OutsidePrefix = %q, %v", prefix, err)
	}
	rest := []string{bin, Command, "[]", "--", "agy"}
	own := []string{"HOME=" + home, "PATH=/node/bin"}
	for name, tc := range map[string]struct{ environ, env, argv []string }{
		"an account's own": {
			[]string{"HOME=/first", "KEY=secret-value", "HOME=/account", "PATH=/account/bin"},
			[]string{"KEY=secret-value"},
			[]string{"HOME=/account", "PATH=/account/bin"},
		},
		"none": {[]string{"KEY=secret-value"}, []string{"KEY=secret-value"}, []string{"-u", "HOME", "-u", "PATH"}},
	} {
		argv, env, err := outsideCommand(prefix[3], rest, tc.environ)
		if want := slices.Concat([]string{"/node/wrapper", "limits", "/usr/bin/env"}, tc.argv, rest); err != nil || !slices.Equal(argv, want) {
			t.Fatalf("%s: argv = %q, %v; want %q", name, argv, err, want)
		}
		if want := slices.Concat(tc.env, own); !slices.Equal(env, want) {
			t.Fatalf("%s: environment = %q, want %q", name, env, want)
		}
		if strings.Contains(strings.Join(argv, " "), "secret-value") {
			t.Fatalf("%s: a value of the environment reached the arguments: %q", name, argv)
		}
	}
}

func TestOutsideStepWithoutAWrapperOrAHomeIsRefused(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "personad")
	for _, step := range []outsideStep{{Home: "relative", Wrapper: []string{"/w"}}, {Home: filepath.Dir(bin)}} {
		if prefix, err := OutsidePrefix(bin, step.Home, "/bin", step.Wrapper); err == nil {
			t.Errorf("OutsidePrefix(%+v) = %q, want a refusal", step, prefix)
		}
	}
	for _, raw := range []string{"", "[]", `{"home":"relative","wrapper":["/w"]}`, `{"home":"/h","wrapper":[]}`} {
		if err := Run([]string{outsideFlag, raw, "--", "/bin/true"}); err == nil || !strings.Contains(err.Error(), "outer wrapper step") {
			t.Errorf("Run with the step %q = %v, want a refusal", raw, err)
		}
	}
}
