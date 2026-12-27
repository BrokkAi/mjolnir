//go:build linux

package core

import (
	"bufio"
	"bytes"
	"fmt"
	"os/exec"
	"strings"
	"testing"
)

// Routing (SameLocation, and through it sameSSHPlace), removal proof
// (sshPlacesDiffer) and MayShareLocation read where ssh arguments connect
// the way OpenSSH does. `ssh -F /dev/null -G` prints the login user, port
// and host ssh would use without connecting. For every pair of spellings,
// routing may call two places the same only when ssh resolves them alike,
// removal proof may call them different only when ssh resolves them apart,
// and MayShareLocation must hold whenever routing or ssh calls them one
// place. Arguments ssh refuses connect nowhere and give no evidence.
// Spellings ssh reads one certain way, such as a flag clustered with
// -p or -l, or an operand that starts with a dash, must also be read:
// routing calls them the same place as the plain spelling.
func TestSSHArgumentPlacesAgreeWithOpenSSH(t *testing.T) {
	if _, err := exec.LookPath("ssh"); err != nil {
		return // no ssh client on this machine
	}
	spellings := [][]string{
		{},
		{"--"},
		{"-v"},
		{"-p", "22"},
		{"-p", "2222"},
		{"-p2222"},
		{"-4p", "2222"},
		{"-4p2222"},
		{"-vvv4p2222"},
		{"-4p", "2200"},
		{"-4p", "2222", "-p", "22"},
		{"-p", "2222", "--"},
		{"-p", "022"},
		{"-o", "Port=2222"},
		{"-oPort=2222"},
		{"-4oPort=2222"},
		{"-4o", "Port=2222"},
		{"-o", "port=2222", "-p", "22"},
		{"-o", "Port 2222"},
		{"-o", "Port= 2222"},
		{"-o", "PORT = 2222"},
		{"-o", "Port==2222"},
		{"-o", ""},
		{"-o", "#Port=2222"},
		{"-o", "\nPort=2222"},
		{"-o", "Port=2222\r"},
		{"-o", `"Port"=2222`},
		{"-o", "ServerAliveInterval=30", "-p", "2222"},
		{"-C", "-p", "2222"},
		{"-c", "aes128-ctr", "-p", "2222"},
		{"-o", "Port=2222 "},
		{"-o", "Port=2222\t"},
		{"-o", "Port=2222\n"},
		{"-i", "-p"},
		{"-i", "-p", "-p", "2222"},
		{"-l", "alice"},
		{"-lalice"},
		{"-vlalice"},
		{"-vl", "alice"},
		{"-vlalice", "-l", "bob"},
		{"-l", "bob"},
		{"-i", "-l"},
		{"-i", "-l", "-l", "bob"},
		{"-o", "User=alice"},
		{"-4o", "User=alice"},
		{"-o", "User=bob", "-l", "alice"},
		{"-o", `User="bob"`},
		{"-l", `"bob"`},
		{"-o", `User="bob"`, "-o", "ServerAliveInterval=30"},
		{"-o", `User="bob"`, "-l", "alice"},
		{"-o", `Port="2222"`},
		{"-o", `Port="2222"`, "-o", "ServerAliveInterval=30"},
		{"-o", `Port="2222"`, "-i", "k1"},
		{"-o", `Port="2222"`, "-i", "k2"},
		{"-o", `Port="2222"`, "-p", "22"},
		{"-o", "Port=#x", "-p", "22"},
		{"-o", "Port=#x", "-p", "2200"},
		{"-o", `User=""`, "-l", "alice"},
		{"-o", `User=""`, "-l", "bob"},
		{"-o", "User=al@corp"},
		{"-l", "al@corp"},
		{"-l", "alice", "-p", "2222"},
		{"-o", "User=alice", "-p", "2222"},
		{"-4p", "2222", "-lalice"},
		{"-p", "2222", "elsewhere"},
		{"elsewhere"},
		{"--", "elsewhere"},
		{"-Z", "-p", "2222"},
		{"-4Z", "-p", "2222"},
	}
	// -o lines in spellings ssh reads in surprising ways (quoted, partly
	// quoted or empty keywords, line breaks, a leading `=`, form feeds) or
	// refuses. Each is tried alone and before -p and -l with two values, so
	// a line the reader takes for Port or User and ssh does not, or the
	// reverse, makes some pair disagree with ssh.
	lines := []string{
		`"ServerAliveInterval" 30`, `"ServerAliveInterval"=30`, `"UserKnownHostsFile" /x`,
		`"Port" 2222`, `"Port"=2222`, `"Port" = 2222`, `"port" 2222`, `"Po"rt 2222`,
		`Po"rt" 2222`, `"Port"2222`, `""Port 2222`, ` ""Port 2222`, `"Port 2222`,
		`'Port' 2222`, `\Port 2222`, `P\ort 2222`, `"P""ort" 2222`, `" Port" 2222`,
		"Port\n2222", "Port\r\n2222", "\fPort 2222", "Port\f2222", "Port=2222\f",
		"=Port 2222", "==Port 2222", "= Port 2222", "Port\t=\t2222", "Port =2222",
		"#Port 2222", " #Port 2222", "Port 2222 #c", "Port 2222 extra", "Port",
		`"User" bob`, `"User"=bob`, `"User" "bob"`, "User\nbob", "USER=bob", `Us"er" bob`,
	}
	var generated [][]string
	for _, line := range lines {
		generated = append(generated,
			[]string{"-o", line},
			[]string{"-o", line, "-p", "22"}, []string{"-o", line, "-p", "2200"},
			[]string{"-o", line, "-l", "alice"}, []string{"-o", line, "-l", "bob"},
		)
	}
	// Spellings ssh reads one certain way, grouped by the place they reach.
	readable := [][][]string{
		{
			{}, {"--"}, {"-v"}, {"-i", "-p"}, {"-i", "-l"}, {"-o", ""}, {"-o", "#Port=2222"},
			{"-o", `"ServerAliveInterval" 30`}, {"-o", `"UserKnownHostsFile" /x`},
			{"-o", ` ""Port 2222`}, {"-o", `"Port 2222`}, {"-o", "==Port 2222"},
		},
		{
			{"-p", "2222"}, {"-p2222"}, {"-4p", "2222"}, {"-4p2222"}, {"-vvv4p2222"},
			{"-4p", "2222", "-p", "22"}, {"-p", "2222", "--"}, {"-o", "Port=2222"},
			{"-oPort=2222"}, {"-4oPort=2222"}, {"-4o", "Port=2222"}, {"-o", "Port 2222"},
			{"-o", "Port= 2222"}, {"-o", "PORT = 2222"}, {"-o", "\nPort=2222"},
			{"-o", "ServerAliveInterval=30", "-p", "2222"}, {"-C", "-p", "2222"},
			{"-c", "aes128-ctr", "-p", "2222"}, {"-i", "-p", "-p", "2222"},
			{"-o", "Port=2222 "}, {"-o", "Port=2222\t"}, {"-o", "Port=2222\r"}, {"-o", "Port=2222\n"},
			{"-o", `"Port" 2222`}, {"-o", `Po"rt" 2222`}, {"-o", `"Port"2222`}, {"-o", `""Port 2222`},
			{"-o", "Port\n2222"}, {"-o", "=Port 2222"}, {"-o", "Port=2222\f"},
			{"-o", `"Port" 2222`, "-p", "22"},
		},
		{
			{"-l", "alice"}, {"-lalice"}, {"-vlalice"}, {"-vl", "alice"},
			{"-vlalice", "-l", "bob"}, {"-o", "User=alice"}, {"-4o", "User=alice"},
		},
		{{"-l", "bob"}, {"-i", "-l", "-l", "bob"}, {"-o", `"User" bob`}, {"-o", "User\nbob"}},
		// A value ssh unquotes is read as its spelling, so it stays one place
		// when only other options or the key change.
		{
			{"-o", `Port="2222"`}, {"-o", `Port="2222"`, "-o", "ServerAliveInterval=30"},
			{"-o", `Port="2222"`, "-i", "k1"}, {"-o", `Port="2222"`, "-i", "k2"},
		},
		{{"-o", `User="bob"`}, {"-o", `User="bob"`, "-o", "ServerAliveInterval=30"}},
		{{"-l", "al@corp"}, {"-o", "User=al@corp"}},
		{{"-l", "alice", "-p", "2222"}, {"-o", "User=alice", "-p", "2222"}, {"-4p", "2222", "-lalice"}},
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
	for _, args := range generated {
		all = append(all, spelling{"dest", args})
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
			if sshPlacesDiffer(location(a).connection(), location(b).connection()) && placeA == placeB {
				t.Errorf("removal proof reads %q %q and %q %q as different places; ssh reaches %s for both", a.destination, a.args, b.destination, b.args, placeA)
			}
			may := location(a).MayShareLocation(location(b))
			if same && !may {
				t.Errorf("%q %q and %q %q are one place for routing but not one that may be shared", a.destination, a.args, b.destination, b.args)
			}
			if placeA == placeB && !may {
				t.Errorf("MayShareLocation reads %q %q and %q %q as different places; ssh reaches %s for both", a.destination, a.args, b.destination, b.args, placeA)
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
	// A value ssh unquotes never equals a value read without doubt, even
	// when ssh reaches the same port: the reader does not decode it. A
	// checkout there may still be the same one.
	for _, pair := range [][2][]string{
		{{"-o", `Port="2222"`}, {"-p", "2222"}},
		{{"-o", `User="bob"`}, {"-l", "bob"}},
	} {
		a, b := spelling{"dest", pair[0]}, spelling{"dest", pair[1]}
		if location(a).SameLocation(location(b)) {
			t.Errorf("routing reads %q and %q as one place", a.args, b.args)
		}
		if !location(a).MayShareLocation(location(b)) {
			t.Errorf("MayShareLocation reads %q and %q as different places", a.args, b.args)
		}
	}
}
