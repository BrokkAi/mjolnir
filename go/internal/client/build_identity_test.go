// Port of the tests in mj-client/src/build_identity.rs.

package client

import (
	"slices"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

const (
	buildIdentityOld = "6a2a07136a2a07136a2a07136a2a07136a2a0713"
	buildIdentityNew = "19485f1719485f1719485f1719485f1719485f17"
)

func buildIdentityBuild(t *testing.T, published string) BuildIdentity {
	t.Helper()
	identity, err := BuildIdentityParse(published)
	if err != nil {
		t.Fatalf("parse %q: %v", published, err)
	}
	return identity
}

// Hard-won: d7250ce22765: U-1: same-release builds displaced a newer daemon on alternate commands
func TestSameReleaseBuildsAreOrderedByCommitThenByFileTime(t *testing.T) {
	client := buildIdentityBuild(t, "2.24.0+"+buildIdentityOld+".c100.m5000")
	order := func(daemon string) DaemonBuildOrder {
		built := buildIdentityBuild(t, daemon)
		return CompareDaemonBuild(&built, &client)
	}
	for _, check := range []struct {
		daemon string
		want   DaemonBuildOrder
	}{
		// A newer commit wins whatever the file times say.
		{"2.24.0+" + buildIdentityNew + ".c200.m1", DaemonBuildOrderNewer},
		{"2.24.0+" + buildIdentityNew + ".c50.m9999", DaemonBuildOrderOlder},
		// One revision: the later file is the later build.
		{"2.24.0+" + buildIdentityOld + ".c100.m6000", DaemonBuildOrderNewer},
		{"2.24.0+" + buildIdentityOld + ".c100.m4000", DaemonBuildOrderOlder},
		{"2.24.0+" + buildIdentityOld + ".c100.m5000", DaemonBuildOrderSame},
		// Releases come first.
		{"2.25.0+" + buildIdentityNew + ".c1", DaemonBuildOrderNewer},
		{"2.23.0", DaemonBuildOrderOlder},
	} {
		if got := order(check.daemon); got != check.want {
			t.Errorf("order(%q) = %v, want %v", check.daemon, got, check.want)
		}
	}
}

// A report must be able to say which daemon and which client ran. The part
// naming the build is read back, shown to a person, ignored when it is absent
// or unknown (an older daemon, a later build), and never changes which build
// is newer.
func TestThePublishedBuildNamesRustOrGoWithoutChangingTheOrder(t *testing.T) {
	goBuild := buildIdentityBuild(t, "3.1.0+"+buildIdentityOld+".c100.m5000.go")
	if implementation, named := goBuild.Implementation(); !named || implementation != core.ImplementationGo {
		t.Fatalf("implementation = %q (named %t), want go", implementation, named)
	}
	if got, want := goBuild.Published(), "3.1.0+"+buildIdentityOld+".c100.m5000.go"; got != want {
		t.Fatalf("published %q, want %q", got, want)
	}
	if got, want := goBuild.Describe(), "3.1.0+6a2a0713, Go build, committed 1970-01-01 00:01:40 UTC, built 1970-01-01 00:00:00 UTC"; got != want {
		t.Fatalf("described %q, want %q", got, want)
	}
	rustBuild := buildIdentityBuild(t, "3.1.0+"+buildIdentityOld+".c100.m5000.rust")
	if implementation, named := rustBuild.Implementation(); !named || implementation != core.ImplementationRust {
		t.Fatalf("implementation = %q (named %t), want rust", implementation, named)
	}
	if got := CompareDaemonBuild(&goBuild, &rustBuild); got != DaemonBuildOrderSame {
		t.Fatalf("order of the Go build against the Rust build = %v, want same", got)
	}

	for _, published := range []string{
		"3.1.0+" + buildIdentityOld + ".c100.m5000",
		"3.1.0+" + buildIdentityOld + ".c100.m5000.zig",
	} {
		unnamed := buildIdentityBuild(t, published)
		if implementation, named := unnamed.Implementation(); named {
			t.Fatalf("%q names the build %q", published, implementation)
		}
		if got, want := unnamed.Describe(), "3.1.0+6a2a0713, committed 1970-01-01 00:01:40 UTC, built 1970-01-01 00:00:00 UTC"; got != want {
			t.Fatalf("described %q, want %q", got, want)
		}
		if got := CompareDaemonBuild(&unnamed, &goBuild); got != DaemonBuildOrderSame {
			t.Fatalf("order of %q against the Go build = %v, want same", published, got)
		}
	}
	if implementation, named := ThisBuild().Implementation(); !named || implementation != core.RunningImplementation {
		t.Fatalf("this build is %q (named %t), want %q", implementation, named, core.RunningImplementation)
	}

	for _, check := range []struct {
		build BuildIdentity
		want  []string
	}{
		{goBuild, []string{"daemon go 3.1.0+6a2a0713", "daemon go 3.1.0", "daemon go"}},
		{buildIdentityBuild(t, "3.0.0+"+buildIdentityOld+".c100.m5000"), []string{"daemon 3.0.0+6a2a0713", "daemon 3.0.0"}},
		{buildIdentityBuild(t, "2.21.0"), []string{"daemon 2.21.0"}},
	} {
		if got := check.build.DaemonStamps(); !slices.Equal(got, check.want) {
			t.Fatalf("daemon stamps %q, want %q", got, check.want)
		}
	}
}

func TestADaemonWithoutAPublishedBuildIsOlderAndMissingFactsAreUnknown(t *testing.T) {
	client := buildIdentityBuild(t, "2.24.0+"+buildIdentityOld+".c100.m5000")
	order := func(daemon string) DaemonBuildOrder {
		built := buildIdentityBuild(t, daemon)
		return CompareDaemonBuild(&built, &client)
	}
	if got := order("2.24.0"); got != DaemonBuildOrderOlder {
		t.Errorf("plain version = %v", got)
	}
	// Different revisions without both commit times, or committed in the
	// same second, cannot be ordered.
	if got := order("2.24.0+" + buildIdentityNew + ".m9999"); got != DaemonBuildOrderUnknown {
		t.Errorf("no commit time = %v", got)
	}
	if got := order("2.24.0+" + buildIdentityNew + ".c100"); got != DaemonBuildOrderUnknown {
		t.Errorf("same commit second = %v", got)
	}
	clientWithoutTime := buildIdentityBuild(t, "2.24.0+"+buildIdentityOld+".m5000")
	daemon := buildIdentityBuild(t, "2.24.0+"+buildIdentityNew+".c1")
	if got := CompareDaemonBuild(&daemon, &clientWithoutTime); got != DaemonBuildOrderUnknown {
		t.Errorf("client without time = %v", got)
	}
	// One revision without both file times.
	if got := order("2.24.0+" + buildIdentityOld + ".c100"); got != DaemonBuildOrderUnknown {
		t.Errorf("one revision without file time = %v", got)
	}
}
