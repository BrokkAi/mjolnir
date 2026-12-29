package core

import (
	"slices"
	"strings"
	"testing"
)

func TestWindowsSSHStorage(t *testing.T) {
	const home = `C:\Users\花🌷`
	const system = `C:\Windows`
	const mount = `C:\mounted data`
	const temp = mount + `\absent`
	const missing = `Z:\missing`
	login := map[string]string{"USERPROFILE": home, "SYSTEMROOT": system, "TEMP": temp}
	input, parse, err := windowsStorageBatch([]string{home, "%TEMP%", temp, missing, system}, login)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{home, `C:\Users`, `C:\`, temp, mount, missing, `Z:\`, system}
	if string(input) != strings.Join(want, "\x00")+"\x00" {
		t.Fatalf("batch %q", input)
	}
	const local = "\t2ccca6e200000000\t4096\t124721407\t79885893\t79885893\x00"
	const other = "\t2\t4096\t100\t99\t3\x00"
	data := home + local + `C:\Users` + local + `C:\` + local + mount + other + system + local
	sample, err := parse(CommandOutput{Status: 123, Stdout: []byte(data)})
	if err != nil {
		t.Fatal(err)
	}
	fs := sample.Filesystems
	if sample.Home == nil || *sample.Home != home || !slices.Equal(sample.UnmeasuredPaths, []string{missing}) || len(fs) != 2 ||
		!slices.Equal(fs[0].Paths, []string{home, system}) || fs[0].QuotaLimited ||
		!slices.Equal(fs[1].Paths, []string{"%TEMP%", temp}) || !fs[1].QuotaLimited || fs[1].AvailableBytes != 3*4096 || fs[1].TotalBytes != 100*4096 {
		t.Fatalf("sample %+v", sample)
	}
}

func TestWindowsSSHStorageIdentities(t *testing.T) {
	const system = `C:\Windows`
	login := map[string]string{"USERPROFILE": `C:\Users\user`, "SYSTEMROOT": system}
	paths := []string{`\\server\one\folder`, `\\server\two\folder`, `C:\a`, `C:\b`}
	input, parse, err := windowsStorageBatch(paths, login)
	if err != nil {
		t.Fatal(err)
	}
	var output strings.Builder
	for _, operand := range strings.Split(strings.TrimSuffix(string(input), "\x00"), "\x00") {
		if operand == `\\server` || operand == `\\server\` {
			t.Fatal("went above UNC share")
		}
		id := "0"
		if strings.HasPrefix(operand, `\\`) {
			id = "ab"
		}
		output.WriteString(operand + "\t" + id + "\t1\t100\t20\t20\x00")
	}
	sample, err := parse(CommandOutput{Stdout: []byte(output.String())})
	if err != nil || len(sample.Filesystems) != 4 {
		t.Fatalf("sample %+v, err %v", sample, err)
	}
}

func TestWindowsSSHStorageRejectsInvalidResponse(t *testing.T) {
	const system = `C:\Windows`
	const root = `C:\`
	login := map[string]string{"USERPROFILE": system, "SYSTEMROOT": system}
	_, parse, err := windowsStorageBatch([]string{root}, login)
	if err != nil {
		t.Fatal(err)
	}
	const row = "\t1\t2\t100\t50\t30\x00"
	const all = root + row + system + row
	for _, tc := range []struct {
		status int
		data   string
	}{
		{123, all}, {1, all}, {123, root + row}, {123, system + row}, {0, system + row},
		{0, all[:len(all)-1]}, {0, all + "\x00"}, {0, all + "private"}, {0, "private" + row + all},
		{0, system + row + root + row}, {0, root + row + all},
		{0, strings.Replace(all, "100", "18446744073709551615", 1)},
		{0, strings.Replace(all, "50", "10", 1)},
		{0, strings.Replace(all, "1", "?", 1)},
	} {
		_, err := parse(CommandOutput{Status: tc.status, Stdout: []byte(tc.data), Stderr: []byte("private")})
		if err == nil || strings.Contains(err.Error(), "private") {
			t.Errorf("status %d data %q: %v", tc.status, tc.data, err)
		}
	}
}

func TestWindowsSSHStorageUsesWorkerTempPrecedence(t *testing.T) {
	const home = `\\host\users\Zoë`
	login := map[string]string{
		"USERPROFILE": home, "LOCALAPPDATA": `\\host\cache`, "TMP": `C:\login`, "TEMP": `D:\temp`, "SYSTEMROOT": `C:\Windows`,
	}
	site := LaunchSite{OS: SshHostOsWindows, Environment: map[string]string{"tEmP": `E:\target`}}
	profile := HarnessProfile{}
	profile.Environment.Insert("TeMP", `\\host\profile\temp`)
	check := func(want string) {
		t.Helper()
		paths := WindowsHarnessStoragePaths(profile.EnvironmentAt(site))
		if got := windowsStoragePath(paths[0], login); got != want {
			t.Fatalf("temporary directory %q, want %q", got, want)
		}
		if got := windowsStoragePath(paths[1], login); got != `\\host\cache\mjolnir\harnesses` {
			t.Fatalf("managed harness directory %q", got)
		}
	}
	check(login["TMP"])
	site.Environment["tmp"] = `F:\target`
	check(`F:\target`)
	profile.Environment.Insert("TMP", `G:\profile`)
	check(`G:\profile`)
	profile.Environment.Insert("TMP", "")
	check(`\\host\profile\temp`)
	profile.Environment.Insert("TeMP", "")
	check(home)
	profile.Environment.Insert("USERPROFILE", "")
	check(login["SYSTEMROOT"])
	view := TargetStorageViewEvaluate("host", new(home), []FilesystemSpace{
		{Mount: "workers", Paths: []string{home + `\.local`}},
		{Mount: "other", Paths: []string{`\\host\cache`}},
	}, nil, func(*FilesystemSpace) *string { return nil }, nil)
	for path, want := range map[string]string{".local/share/hel": "workers", `\\HOST\CACHE\mjolnir`: "other"} {
		if got := view.FilesystemFor(path); got == nil || got.Mount != want {
			t.Fatalf("%q matched %+v, want %s", path, got, want)
		}
	}
}

func TestWindowsSSHStorageLiteralPercentPrefix(t *testing.T) {
	const home = `C:\Users\dev`
	login := map[string]string{"USERPROFILE": home, "LOCALAPPDATA": `D:\local`}
	for path, want := range map[string]string{
		`%projects\work`:      home + `\%projects\work`,
		`%TMP%files\work`:     home + `\%TMP%files\work`,
		`%LOCALAPPDATA%\Temp`: `D:\local\Temp`,
		`%USERPROFILE%`:       home,
	} {
		if got := windowsStoragePath(path, login); got != want {
			t.Errorf("resolved %q as %q, want %q", path, got, want)
		}
	}
	if got := NormalizeTargetPath(`%projects\work`, new(home)); got != "c:/users/dev/%projects/work" {
		t.Errorf("literal workspace alias %q", got)
	}
}
