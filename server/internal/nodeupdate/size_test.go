package nodeupdate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

// personad on linux-amd64 at 81cd4fb185, built as a release (-s -w, the web client and runtime packages embedded). The
// node's limit was 268,435,456 bytes then, so every Redeploy of such a node was refused.
const releasedPersonadSize = 273_338_528

func beginSpec(size int64, sum, version string) proto.NodeUpdateBeginParams {
	return proto.NodeUpdateBeginParams{Size: size, SHA256: sum, Version: version}
}

func validSum() string {
	sum := sha256.Sum256([]byte("package"))
	return hex.EncodeToString(sum[:])
}

// The build that a node refused is taken, with room for it to grow by half.
func TestBeginTakesTodaysPackageWithRoomToGrow(t *testing.T) {
	for _, size := range []int64{releasedPersonadSize, releasedPersonadSize * 3 / 2} {
		m, _, _ := testManager(t)
		if _, err := m.Begin(beginSpec(size, validSum(), "next")); err != nil {
			t.Errorf("a package of %d bytes: %v", size, err)
		}
	}
}

// What is wrong with a package is said by itself, in words a person can act on: its size, its checksum or its version.
func TestBeginSaysWhatIsWrongWithThePackage(t *testing.T) {
	m, _, _ := testManager(t)
	for _, tc := range []struct {
		name string
		spec proto.NodeUpdateBeginParams
		want string
	}{
		{"too big", beginSpec(600<<20, validSum(), "next"), "更新包太大：有 600 MB，这台电脑上的 Persona 最多接收 512 MB"},
		{"empty", beginSpec(0, validSum(), "next"), "更新包是空的，没有东西可装"},
		{"no checksum", beginSpec(1<<20, "", "next"), "更新包没有附上可用的校验值，这台电脑无法确认内容是否完整"},
		{"a short checksum", beginSpec(1<<20, "abcd", "next"), "更新包没有附上可用的校验值，这台电脑无法确认内容是否完整"},
		{"no version", beginSpec(1<<20, validSum(), "  "), "更新包没有写明有效的版本号"},
		{"an endless version", beginSpec(1<<20, validSum(), strings.Repeat("v", 257)), "更新包没有写明有效的版本号"},
		{"the version it runs", beginSpec(1<<20, validSum(), "old"), "这台电脑已经是这个版本，不用更新"},
	} {
		if _, err := m.Begin(tc.spec); err == nil || err.Error() != tc.want {
			t.Errorf("%s: %v, want %q", tc.name, err, tc.want)
		}
	}
}

// The checks after the transfer say it as plainly, and still refuse: a changed byte, a cut file, another build.
func TestValidateSaysWhatIsWrongWithTheReceivedFile(t *testing.T) {
	m, data, _ := testManager(t)
	path := m.exe + ".received"
	for _, tc := range []struct {
		name string
		file []byte
		spec proto.NodeUpdateBeginParams
		want string
	}{
		{"cut short", data[:len(data)-1], spec(data, "next"), "收到的更新包大小不对，可能没有传完整。请再试一次"},
		{"a changed byte", append([]byte{data[0] ^ 1}, data[1:]...), spec(data, "next"), "收到的更新包校验值对不上，内容可能在传输中损坏了。请再试一次"},
		{"another version", data, spec(data, "other"), "更新包的版本不对：里面是 next，要装的是 other"},
	} {
		if err := os.WriteFile(path, tc.file, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := validate(context.Background(), path, tc.spec); err == nil || err.Error() != tc.want {
			t.Errorf("%s: %v, want %q", tc.name, err, tc.want)
		}
	}
	if got, want := wrongPlatform("darwin", "arm64").Error(), "更新包是给 darwin/arm64 用的，不能装在这台电脑上"; got != want {
		t.Errorf("another platform: %q, want %q", got, want)
	}
}

// Each of the node's texts, and the English ones older nodes send, comes out in the reader's language.
func TestPackageTextsTranslate(t *testing.T) {
	for _, text := range []string{
		checkBegin(beginSpec(600<<20, validSum(), "next")).Error(),
		checkBegin(beginSpec(0, validSum(), "next")).Error(),
		checkBegin(beginSpec(1, "", "next")).Error(),
		checkBegin(beginSpec(1, validSum(), "")).Error(),
		ExplainLegacyRefusal(beginSpec(releasedPersonadSize, validSum(), "next")).Error(),
		wrongPlatform("darwin", "arm64").Error(),
		LegacyBeginRefusal,
		"node executable size mismatch",
		"node executable sha256 mismatch",
		"node executable self-check version or platform mismatch",
		"node already runs the target version",
	} {
		shown := map[string]bool{text: true}
		for _, l := range []i18n.Lang{i18n.ZhHans, i18n.En, i18n.Ja} {
			got := i18n.DeploymentText(l, text)
			if strings.Contains(got, "node executable") || got == "" || l != i18n.ZhHans && shown[got] {
				t.Errorf("%q in %s: %q", text, l, got)
			}
			shown[got] = true
		}
	}
}

// Nodes from before the limit was raised refuse with one text for all three reasons. The hub knows what it offered.
func TestExplainLegacyRefusal(t *testing.T) {
	want := "更新包太大：有 260.7 MB，这台电脑上的 Persona 版本较旧，最多接收 256 MB。请在那台电脑上手动更新一次 Persona，以后就能从这里更新"
	if err := ExplainLegacyRefusal(beginSpec(releasedPersonadSize, validSum(), "next")); err == nil || err.Error() != want {
		t.Errorf("too big for an older node: %v, want %q", err, want)
	}
	if err := ExplainLegacyRefusal(beginSpec(LegacyMaxSize, validSum(), "next")); err != nil {
		t.Errorf("a package those nodes take: %v", err)
	}
	if err := ExplainLegacyRefusal(beginSpec(1, "", "next")); err == nil || !strings.Contains(err.Error(), "校验值") {
		t.Errorf("no checksum: %v", err)
	}
}

// The scripts that build the node programs stop well before nodes refuse one, and warn while older nodes do.
func TestCheckPackageSize(t *testing.T) {
	if PackageBudget > MaxSize*4/5 || PackageBudget <= releasedPersonadSize {
		t.Fatalf("budget %d: over four fifths of the limit %d, or under the build it has to let through", int64(PackageBudget), int64(MaxSize))
	}
	for _, tc := range []struct {
		size         int64
		warns, fails bool
	}{
		{LegacyMaxSize, false, false},
		{LegacyMaxSize + 1, true, false},
		{releasedPersonadSize, true, false},
		{PackageBudget, true, false},
		{PackageBudget + 1, false, true},
		{MaxSize, false, true},
	} {
		warning, err := CheckPackageSize(tc.size)
		if (warning != "") != tc.warns || (err != nil) != tc.fails {
			t.Errorf("%d bytes: warning %q, error %v", tc.size, warning, err)
		}
	}
}

func TestMegabytesNeverRoundsDown(t *testing.T) {
	for n, want := range map[int64]string{1: "0.1", 256 << 20: "256", 256<<20 + 1: "256.1", releasedPersonadSize: "260.7", 512 << 20: "512"} {
		if got := Megabytes(n); got != want {
			t.Errorf("%d bytes: %s, want %s", n, got, want)
		}
	}
}
