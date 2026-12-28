//go:build linux

package core

import (
	"bufio"
	"bytes"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// Routing (SameLocation, and through it sameSSHPlace), removal proof
// (compareSSHPlaces calling two places different) and MayShareLocation must
// never contradict OpenSSH. `ssh -F /dev/null -G` prints the login user, port
// and host ssh would use without connecting. For every pair of spellings,
// routing may call two places the same only when ssh resolves them alike,
// removal proof may call them different only when ssh resolves them apart,
// and MayShareLocation must hold whenever routing or ssh calls them one
// place. Arguments ssh refuses connect nowhere and give no evidence.
// Plain spellings must also be read: an access option or another plain
// spelling of the same user or port is the same place.
func TestSSHArgumentPlacesAgreeWithOpenSSH(t *testing.T) {
	if _, err := exec.LookPath("ssh"); err != nil {
		return // no ssh client on this machine
	}
	spellings := [][]string{
		{}, {"--"}, {"-v"}, {"-vvv"}, {"-i", "k1"}, {"-i", "-p"},
		{"-o", "ServerAliveInterval=30"}, {"-o", "IdentityFile=k2"},
		{"-o", "ServerAliveInterval  30"}, {"-o", "ServerAliveInterval\t60"},
		{"-S", "/tmp/s1"}, {"-c", "aes128-ctr", "-p", "2222"},
		{"-p", "22"}, {"-p", "2222"}, {"-p2222"}, {"-p", "02222"}, {"-p", "2200"},
		{"-4p", "2222"}, {"-4p2222"}, {"-4p", "2222", "-p", "22"}, {"-p", "2222", "-p", "22"},
		{"-i", "-p", "-p", "2222"}, {"-p", "ssh"},
		{"-o", "Port=2222"}, {"-oPort=2222"}, {"-o", "port 2222"}, {"-o", "Port= 2222"},
		{"-o", `Port="2222"`}, {"-o", "Port=2222 "}, {"-o", "#Port=2222"}, {"-o", "\nPort=2222"},
		{"-o", `"Port"=2222`}, {"-o", "port=2222", "-p", "22"},
		{"-l", "alice"}, {"-lalice"}, {"-l", "bob"}, {"-vlalice"}, {"-vlalice", "-l", "bob"},
		{"-l", "alice", "-l", "bob"}, {"-i", "-l", "-l", "bob"}, {"-l", "Alice"}, {"-l", "al@corp"},
		{"-o", "User=alice"}, {"-o", "USER=bob", "-l", "alice"}, {"-o", `User="bob"`}, {"-o", "User=%r"},
		{"-l", "alice", "-p", "2222"}, {"-o", "User=alice", "-p2222"},
		{"-vvv4p2222"}, {"-vl", "alice"}, {"-o", "ForwardX11=no"}, {"-o", "ForwardX11=no", "-p", "2222"},
		{"-o", "HostName=elsewhere"}, {"-o", "HostName=elsewhere", "-p", "2222"},
		// A value this does not read shadows a later one, as ssh keeps the
		// first value it sees.
		{"-o", `Port="2222"`, "-p", "22"}, {"-o", `Port="2222"`, "-p", "2200"}, {"-p", "22", "-o", `Port="2222"`},
		{"-o", `"User" bob`}, {"-o", `"User" bob`, "-l", "alice"}, {"-o", "IdentityFile=k\nPort=2222"},
		{"-J", "bastion"}, {"-J", "bastion", "-p", "2222"}, {"-F", "/dev/null"},
		{"-p", "2222", "elsewhere"}, {"elsewhere"}, {"--", "elsewhere"}, {"-Z", "-p", "2222"},
	}
	// Plain spellings, grouped by the place they reach, that routing must
	// read as one place.
	readable := [][][]string{
		{
			{}, {"-v"}, {"-vvv"}, {"-i", "k1"}, {"-o", "ServerAliveInterval=30"}, {"-o", "IdentityFile=k2"},
			{"-o", "ServerAliveInterval  30", "-i", "k1"}, {"-o", "ServerAliveInterval\t60", "-i", "k2"},
			{"-S", "/tmp/s1"}, {"-S/tmp/s2", "-i", "k1"}, {"-c", "aes128-ctr"}, {"-caes256-ctr", "-S", "/tmp/s1"},
			{"-m", "hmac-sha2-256", "-E", "/tmp/log"},
			// The options Mjolnir adds after a machine's arguments, with a
			// rotated key, and an EC2 machine's options.
			{"-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=accept-new", "-o", "ConnectTimeout=15", "-i", "k1"},
			{"-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=accept-new", "-o", "ConnectTimeout=15", "-i", "k2"},
			{"-o", "IdentitiesOnly=yes", "-o", "StrictHostKeyChecking=accept-new", "-o", "UserKnownHostsFile=/k/known_hosts"},
		},
		{
			{"-p", "2222"}, {"-p2222"}, {"-p", "02222"}, {"-o", "Port=2222"}, {"-oPort=2222"},
			{"-o", "port 2222"}, {"-p", "2222", "-p", "22"}, {"-i", "-p", "-p", "2222"},
			{"-vp", "2222"}, {"-vp2222"}, {"-vvvCp2222"}, {"-vp", "2222", "-p", "22"},
		},
		// The address family is kept, so spellings under one family are
		// one place.
		{
			{"-4p", "2222"}, {"-4p2222"}, {"-vvv4p2222"}, {"-4p", "2222", "-p", "22"},
			{"-4", "-p", "2222", "-i", "k1"}, {"-v4ik2", "-p2222"},
		},
		{
			{"-l", "alice"}, {"-lalice"}, {"-o", "User=alice"}, {"-l", "alice", "-l", "bob"},
			{"-o", "USER=alice", "-l", "bob"}, {"-vlalice"}, {"-vl", "alice"}, {"-vlalice", "-l", "bob"},
		},
		// An unread option that stays the same does not stop a key from
		// following the machine.
		{{"-o", "ForwardX11=no"}, {"-o", "ForwardX11=no", "-i", "k1"}, {"-o", "ForwardX11=no", "-i", "k2"}},
		{
			{"-o", "ForwardX11=no", "-p", "2222"}, {"-o", "ForwardX11=no", "-p2222", "-i", "k2"},
			{"-vp2222", "-o", "ForwardX11=no", "-i", "k1"}, {"-o", "ForwardX11=no", "-vp", "2222", "-i", "k2"},
		},
		{{"-l", "alice", "-p", "2222"}, {"-o", "User=alice", "-p2222"}},
		{{"-o", "HostName=elsewhere", "-p", "2222"}, {"-o", "HostName=elsewhere", "-p2222"}},
	}
	// Pairs whose arguments may change where ssh connects in ways this does
	// not read: routing must not follow the change, and nothing may treat
	// them as certainly another place.
	unread := [][2][]string{
		{{"-o", "HostName=elsewhere"}, {}},
		{{"-J", "bastion"}, {}},
		{{"-F", "/dev/null"}, {}},
		{{"-o", "Port= 2222"}, {"-p", "2222"}},
		{{"-o", "ForwardX11=no"}, {}},
		{{"-4"}, {}}, {{"-4"}, {"-6"}}, {{"-4p2222"}, {"-p", "2222"}}, {{"-6", "-l", "alice"}, {"-4"}},
		{{"-o", `Port="2222"`}, {"-p", "2222"}},
		{{"-o", `User="bob"`}, {"-l", "bob"}},
		{{}, {"-p", "22"}},
	}

	type spelling struct {
		destination string
		args        []string
	}
	const refused = "ssh refuses the arguments"
	resolved := map[string]string{}
	resolve := func(spelled spelling) string {
		key := fmt.Sprintf("%q %q", spelled.destination, spelled.args)
		if place, ok := resolved[key]; ok {
			return place
		}
		command := exec.Command("ssh", append(append([]string{"-F", "/dev/null", "-G"}, spelled.args...), spelled.destination)...)
		output, err := RunWithInput(command, nil)
		if err != nil {
			t.Fatalf("run ssh -G %s: %v", key, err)
		}
		place := refused
		if output.Status.Success() {
			fields := map[string]string{}
			lines := bufio.NewScanner(bytes.NewReader(output.Stdout))
			for lines.Scan() {
				if key, value, ok := strings.Cut(lines.Text(), " "); ok {
					fields[key] = value
				}
			}
			place = fmt.Sprintf("%s@%s:%s", fields["user"], fields["hostname"], fields["port"])
		}
		resolved[key] = place
		return place
	}
	location := func(spelled spelling) ManagedWorktreeTargetSsh {
		return ManagedWorktreeTargetSsh{Destination: spelled.destination, SSHArgs: spelled.args}
	}

	// The destination's user@ is what -l and -o User override, so every
	// spelling is also tried with a user in the destination, including one
	// that holds `@` (ssh splits the destination at its last `@`).
	var all []spelling
	for _, destination := range []string{"dest", "alice@dest", "al@corp@dest"} {
		for _, args := range spellings {
			all = append(all, spelling{destination, args})
		}
	}
	// A key or keepalive that changes beside any other arguments follows
	// the machine, whether or not those arguments are read: each spelling
	// with one key is the same place as with another, with a keepalive,
	// or with Mjolnir's appended options. Only arguments whose structure
	// cannot be read (a word ssh takes as the host, an unknown flag) hide
	// the options after them.
	k1, k2 := "k1", "k2"
	for _, args := range spellings {
		with := func(extra ...string) []string { return append(slices.Clone(args), extra...) }
		variants := []spelling{
			{"dest", with("-i", k1)}, {"dest", with("-i", k2)},
			{"dest", with("-o", "ServerAliveInterval=30", "-i", k2)},
			{"dest", SSHArgsWithIdentity(args, &k1)}, {"dest", SSHArgsWithIdentity(args, &k2)},
		}
		all = append(all, variants...)
		if resolve(spelling{"dest", args}) == refused || slices.ContainsFunc(args, func(arg string) bool {
			return arg == "--" || arg == "elsewhere" || arg == "-Z"
		}) {
			continue
		}
		for _, a := range variants {
			for _, b := range variants {
				if !location(a).SameLocation(location(b)) {
					t.Errorf("routing reads %q and %q as different places", a.args, b.args)
				}
			}
		}
	}
	for i, a := range all {
		for _, b := range all[i+1:] {
			placeA, placeB := resolve(a), resolve(b)
			// ssh connects nowhere with arguments it refuses, so they give
			// no evidence of a place.
			if placeA == refused || placeB == refused {
				continue
			}
			same := location(a).SameLocation(location(b))
			if same && placeA != placeB {
				t.Errorf("routing reads %q %q and %q %q as one place; ssh reaches %s and %s", a.destination, a.args, b.destination, b.args, placeA, placeB)
			}
			if sameSSHPlace(location(a).connection(), location(b).connection()) && placeA != placeB {
				t.Errorf("machine routing reads %q %q and %q %q as one place; ssh reaches %s and %s", a.destination, a.args, b.destination, b.args, placeA, placeB)
			}
			may := location(a).MayShareLocation(location(b))
			if !may && placeA == placeB {
				t.Errorf("removal proof reads %q %q and %q %q as different places; ssh reaches %s for both", a.destination, a.args, b.destination, b.args, placeA)
			}
			if same && !may {
				t.Errorf("%q %q and %q %q are one place for routing but not one that may be shared", a.destination, a.args, b.destination, b.args)
			}
		}
	}
	// A machine's host may hold a user. Mjolnir gives ssh the user and
	// host joined (`alice@bob@dest`), and ssh splits that at its last `@`.
	bob, alice := "bob", "alice"
	machines := []SshConnection{
		{Host: "bob@dest", ExtraArgs: []string{"-l", "alice"}}, {Host: "bob@dest", User: &alice},
		{Host: "bob@dest"}, {Host: "dest", User: &bob}, {Host: "dest", User: &bob, ExtraArgs: []string{"-i", "k2"}},
		{Host: "dest", ExtraArgs: []string{"-l", "alice"}}, {Host: "dest", User: &alice},
	}
	for i, a := range machines {
		for _, b := range machines[i+1:] {
			placeA, placeB := resolve(spelling{sshDestination(&a), a.ExtraArgs}), resolve(spelling{sshDestination(&b), b.ExtraArgs})
			switch compareSSHPlaces(a, b) {
			case sshPlaceSame:
				if placeA != placeB {
					t.Errorf("machine routing reads %+v and %+v as one place; ssh reaches %s and %s", a, b, placeA, placeB)
				}
			case sshPlaceDifferent:
				if placeA == placeB {
					t.Errorf("removal proof reads %+v and %+v as different places; ssh reaches %s for both", a, b, placeA)
				}
			case sshPlaceUnknown:
			}
		}
	}
	if compareSSHPlaces(machines[2], machines[4]) != sshPlaceSame {
		t.Errorf("a host that holds the user is not the same place as that user and host")
	}
	// Whenever recorded settings follow a machine, the refreshed connection
	// gives ssh the machine's command line and keeps the recorded host,
	// which the placement's locator names.
	for _, recorded := range machines {
		for _, machine := range machines {
			settings := TargetRuntimeSettings{Kind: TargetTemplateSshBare{}.KindName(), Connection: TargetConnectionSsh{SSH: recorded}}
			refreshed := settings.FollowingMachine(MachineSsh{SSH: machine})
			if refreshed == nil {
				continue
			}
			connection := refreshed.Connection.(TargetConnectionSsh).SSH
			got, want := SshTargetFromSshConnection(&connection), SshTargetFromSshConnection(&machine)
			if got.Destination != want.Destination || !slices.Equal(got.SSHArgs, want.SSHArgs) || connection.Host != recorded.Host {
				t.Errorf("following %+v from %+v gives %+v", machine, recorded, connection)
			}
		}
	}

	for _, group := range readable {
		for _, a := range group {
			for _, b := range group {
				a, b := spelling{"dest", a}, spelling{"dest", b}
				if placeA, placeB := resolve(a), resolve(b); placeA != placeB || placeA == refused {
					t.Fatalf("the readable group holds %q at %s and %q at %s", a.args, placeA, b.args, placeB)
				}
				if !location(a).SameLocation(location(b)) {
					t.Errorf("routing reads %q and %q as different places; ssh reaches %s for both", a.args, b.args, resolve(a))
				}
			}
		}
	}
	for _, pair := range unread {
		a, b := spelling{"dest", pair[0]}, spelling{"dest", pair[1]}
		if location(a).SameLocation(location(b)) {
			t.Errorf("routing reads %q and %q as one place", a.args, b.args)
		}
		if !location(a).MayShareLocation(location(b)) {
			t.Errorf("MayShareLocation reads %q and %q as different places", a.args, b.args)
		}
	}
}
