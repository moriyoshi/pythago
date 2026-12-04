package main

import "testing"

// pyzmq 27.3.0's and pyreqwest 0.15.1's file names (a selection), plus decoys.
var files = []string{
	"pyzmq-27.3.0-cp312-abi3-macosx_10_15_universal2.whl",
	"pyzmq-27.3.0-cp312-abi3-manylinux_2_26_aarch64.manylinux_2_28_aarch64.whl",
	"pyzmq-27.3.0-cp312-abi3-manylinux_2_26_x86_64.manylinux_2_28_x86_64.whl",
	"pyzmq-27.3.0-cp312-abi3-musllinux_1_2_aarch64.whl",
	"pyzmq-27.3.0-cp312-abi3-win_amd64.whl",
	"pyzmq-27.3.0-cp312-abi3-win_arm64.whl",
	"pyzmq-27.3.0-cp313-cp313-android_24_arm64_v8a.whl",
	"pyzmq-27.3.0-cp314-cp314t-macosx_10_15_universal2.whl",
	"pyzmq-27.3.0-cp314-cp314t-manylinux_2_26_aarch64.manylinux_2_28_aarch64.whl",
	"pyzmq-27.3.0-cp314-cp314t-win_arm64.whl",
	"pyzmq-27.3.0-pp310-pypy310_pp73-manylinux_2_26_aarch64.manylinux_2_28_aarch64.whl",
	"pyreqwest-0.15.1-cp313-cp313-macosx_10_12_x86_64.whl",
	"pyreqwest-0.15.1-cp313-cp313-macosx_11_0_arm64.whl",
	"pyreqwest-0.15.1-cp313-cp313-manylinux_2_17_aarch64.manylinux2014_aarch64.whl",
	"pyreqwest-0.15.1-cp313-cp313-musllinux_1_1_aarch64.whl",
	"pyreqwest-0.15.1-cp314-cp314t-manylinux_2_17_aarch64.manylinux2014_aarch64.whl",
	"pyreqwest-0.15.1-cp314-cp314-manylinux_2_17_aarch64.manylinux2014_aarch64.whl",
	"decoy-1.0-cp313-cp313-manylinux_2_34_aarch64.whl", // newer glibc than the floor
	"decoy-1.0-cp313-cp313-macosx_14_0_arm64.whl",      // newer macOS than the floor
	"decoy-1.0-cp312-abi3-manylinux_2_17_aarch64.whl",  // only abi3: not for 3.14t
	"pure-1.0-py3-none-any.whl",
	"both-1.0-cp313-cp313-manylinux_2_17_aarch64.whl",  // ABI-specific beats
	"both-1.0-cp312-abi3-manylinux_2_28_aarch64.whl",   // the stable ABI
	"glibc-1.0-cp313-cp313-manylinux_2_17_aarch64.whl", // the newest glibc that fits
	"glibc-1.0-cp313-cp313-manylinux_2_28_aarch64.whl", // wins
	"pyzmq-27.3.0-cp315-cp315t-manylinux_2_26_aarch64.manylinux_2_28_aarch64.whl",
	"pyreqwest-0.15.1-cp315-cp315-manylinux_2_17_aarch64.manylinux2014_aarch64.whl",
	"stable-1.0-cp315-abi3t-manylinux_2_17_aarch64.whl",     // only abi3t: 3.15t and later
	"dual-1.0-cp315-abi3.abi3t-manylinux_2_17_aarch64.whl",  // both stable ABIs
	"dual-1.0-cp315-cp315t-manylinux_2_17_aarch64.whl",      // ABI-specific beats it
	"older-1.0-cp312-abi3.abi3t-manylinux_2_17_aarch64.whl", // an older stable ABI
	// bcrypt 5.1.0's (a selection): abi3.abi3t for 3.15, plain abi3 for older ones.
	"bcrypt-5.1.0-cp39-abi3-manylinux_2_28_aarch64.whl",
	"bcrypt-5.1.0-cp39-abi3-win_amd64.whl",
	"bcrypt-5.1.0-cp314-cp314t-manylinux_2_28_aarch64.whl",
	"bcrypt-5.1.0-cp315-abi3.abi3t-macosx_11_0_arm64.whl",
	"bcrypt-5.1.0-cp315-abi3.abi3t-manylinux_2_28_aarch64.whl",
	"bcrypt-5.1.0-cp315-abi3.abi3t-manylinux_2_34_aarch64.whl",
	"bcrypt-5.1.0-cp315-abi3.abi3t-win_amd64.whl",
	"bcrypt-5.1.0-cp315-abi3.abi3t-win_arm64.whl",
}

func pick(t *testing.T, tg target, prefix string) string {
	best, bestRank := "", 0
	for _, f := range files {
		if len(f) < len(prefix) || f[:len(prefix)] != prefix {
			continue
		}
		if r, ok := tg.rank(f); ok && (best == "" || r < bestRank) {
			best, bestRank = f, r
		}
	}
	return best
}

func TestChoice(t *testing.T) {
	for _, tc := range []struct{ python, variant, target, pkg, want string }{
		{"3.13", "", "linux/arm64", "pyzmq-", "pyzmq-27.3.0-cp312-abi3-manylinux_2_26_aarch64.manylinux_2_28_aarch64.whl"},
		{"3.14", "freethreaded", "linux/arm64", "pyzmq-", "pyzmq-27.3.0-cp314-cp314t-manylinux_2_26_aarch64.manylinux_2_28_aarch64.whl"},
		{"3.13", "", "linux/amd64", "pyzmq-", "pyzmq-27.3.0-cp312-abi3-manylinux_2_26_x86_64.manylinux_2_28_x86_64.whl"},
		{"3.13", "", "darwin/arm64", "pyzmq-", "pyzmq-27.3.0-cp312-abi3-macosx_10_15_universal2.whl"},
		{"3.14", "freethreaded", "darwin/amd64", "pyzmq-", "pyzmq-27.3.0-cp314-cp314t-macosx_10_15_universal2.whl"},
		{"3.13", "", "windows/arm64", "pyzmq-", "pyzmq-27.3.0-cp312-abi3-win_arm64.whl"},
		{"3.14", "freethreaded", "windows/arm64", "pyzmq-", "pyzmq-27.3.0-cp314-cp314t-win_arm64.whl"},
		{"3.14", "freethreaded", "windows/amd64", "pyzmq-", ""}, // no cp314t win_amd64 above; never abi3
		{"3.13", "", "linux/arm64", "pyreqwest-", "pyreqwest-0.15.1-cp313-cp313-manylinux_2_17_aarch64.manylinux2014_aarch64.whl"},
		{"3.14", "freethreaded", "linux/arm64", "pyreqwest-", "pyreqwest-0.15.1-cp314-cp314t-manylinux_2_17_aarch64.manylinux2014_aarch64.whl"},
		{"3.14", "", "linux/arm64", "pyreqwest-", "pyreqwest-0.15.1-cp314-cp314-manylinux_2_17_aarch64.manylinux2014_aarch64.whl"},
		{"3.13", "", "darwin/arm64", "pyreqwest-", "pyreqwest-0.15.1-cp313-cp313-macosx_11_0_arm64.whl"},
		{"3.13", "", "darwin/amd64", "pyreqwest-", "pyreqwest-0.15.1-cp313-cp313-macosx_10_12_x86_64.whl"},
		{"3.13", "", "linux/arm64", "decoy-", "decoy-1.0-cp312-abi3-manylinux_2_17_aarch64.whl"},
		{"3.14", "freethreaded", "linux/arm64", "decoy-", ""},
		{"3.13", "", "darwin/arm64", "decoy-", ""},
		{"3.14", "freethreaded", "windows/amd64", "pure-", "pure-1.0-py3-none-any.whl"},
		{"3.13", "", "linux/arm64", "both-", "both-1.0-cp313-cp313-manylinux_2_17_aarch64.whl"},
		{"3.13", "", "linux/arm64", "glibc-", "glibc-1.0-cp313-cp313-manylinux_2_28_aarch64.whl"},
		{"3.15", "", "linux/arm64", "pyzmq-", "pyzmq-27.3.0-cp312-abi3-manylinux_2_26_aarch64.manylinux_2_28_aarch64.whl"},
		{"3.15", "freethreaded", "linux/arm64", "pyzmq-", "pyzmq-27.3.0-cp315-cp315t-manylinux_2_26_aarch64.manylinux_2_28_aarch64.whl"},
		{"3.15", "", "linux/arm64", "pyreqwest-", "pyreqwest-0.15.1-cp315-cp315-manylinux_2_17_aarch64.manylinux2014_aarch64.whl"},
		{"3.15", "freethreaded", "linux/arm64", "stable-", "stable-1.0-cp315-abi3t-manylinux_2_17_aarch64.whl"},
		{"3.15", "", "linux/arm64", "stable-", ""},             // abi3t only: pip offers it to free-threaded builds
		{"3.14", "freethreaded", "linux/arm64", "stable-", ""}, // 3.14t has no abi3t
		{"3.16", "freethreaded", "linux/arm64", "stable-", "stable-1.0-cp315-abi3t-manylinux_2_17_aarch64.whl"},
		{"3.15", "freethreaded", "linux/arm64", "dual-", "dual-1.0-cp315-cp315t-manylinux_2_17_aarch64.whl"},
		{"3.15", "", "linux/arm64", "dual-", "dual-1.0-cp315-abi3.abi3t-manylinux_2_17_aarch64.whl"},
		{"3.15", "freethreaded", "linux/arm64", "older-", "older-1.0-cp312-abi3.abi3t-manylinux_2_17_aarch64.whl"},
		{"3.14", "freethreaded", "linux/arm64", "older-", ""},
		{"3.15", "freethreaded", "linux/arm64", "decoy-", ""}, // abi3 only: never free-threaded
		// py's TestAbi3tExtension: the abi3t build on both 3.15 builds, never cp39-abi3.
		{"3.15", "", "linux/arm64", "bcrypt-", "bcrypt-5.1.0-cp315-abi3.abi3t-manylinux_2_28_aarch64.whl"},
		{"3.15", "freethreaded", "linux/arm64", "bcrypt-", "bcrypt-5.1.0-cp315-abi3.abi3t-manylinux_2_28_aarch64.whl"},
		{"3.15", "", "windows/amd64", "bcrypt-", "bcrypt-5.1.0-cp315-abi3.abi3t-win_amd64.whl"},
		{"3.15", "freethreaded", "windows/arm64", "bcrypt-", "bcrypt-5.1.0-cp315-abi3.abi3t-win_arm64.whl"},
		{"3.15", "freethreaded", "darwin/arm64", "bcrypt-", "bcrypt-5.1.0-cp315-abi3.abi3t-macosx_11_0_arm64.whl"},
		{"3.15", "", "darwin/amd64", "bcrypt-", ""}, // no macOS x86_64 wheel: test-wheels.txt leaves it out
	} {
		tg, err := newTarget(tc.python, tc.variant, tc.target, "2.28", "11.0")
		if err != nil {
			t.Fatal(err)
		}
		if got := pick(t, tg, tc.pkg); got != tc.want {
			t.Errorf("%s %s %s %s: %q, want %q", tc.python, tc.variant, tc.target, tc.pkg, got, tc.want)
		}
	}
}

// TestApplies: a pin's conditions after the semicolon (ci/test-wheels.txt).
func TestApplies(t *testing.T) {
	for _, tc := range []struct {
		cond, python, target string
		want                 bool
	}{
		{"", "3.13", "linux/arm64", true},
		{" python >= 3.15, target != darwin/amd64", "3.15", "linux/arm64", true},
		{" python >= 3.15, target != darwin/amd64", "3.16", "windows/amd64", true},
		{" python >= 3.15, target != darwin/amd64", "3.14", "linux/arm64", false},
		{" python >= 3.15, target != darwin/amd64", "3.15", "darwin/amd64", false},
		{" python >= 3.15, target != darwin/amd64", "3.15", "darwin/arm64", true},
		{"python<3.15", "3.13", "linux/amd64", true},
		{"python<3.15", "3.15", "linux/amd64", false},
		{"python<=3.15", "3.15", "linux/amd64", true},
		{"python>3.15", "3.15", "linux/amd64", false},
		{"python==3.15", "3.15", "linux/amd64", true},
		{"python!=3.15", "3.15", "linux/amd64", false},
		{"target==windows/arm64", "3.15", "windows/arm64", true},
		{"target==windows/arm64", "3.15", "windows/amd64", false},
	} {
		got, err := applies(tc.cond, tc.python, tc.target)
		if err != nil || got != tc.want {
			t.Errorf("applies(%q, %s, %s) = %v, %v; want %v", tc.cond, tc.python, tc.target, got, err, tc.want)
		}
	}
	for _, cond := range []string{"python", "python = 3.15", "python ! 3.15", "python >= 3", "target < linux/arm64", "glibc >= 2.28"} {
		if _, err := applies(cond, "3.15", "linux/arm64"); err == nil {
			t.Errorf("applies(%q): no error", cond)
		}
	}
}
