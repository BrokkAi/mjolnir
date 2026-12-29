package core

import (
	"encoding/binary"
	"testing"
	"unicode/utf16"
)

func TestWindowsSSHStorage(t *testing.T) {
	const profile = `c:\Users\花🌷`
	env := "USERPROFILE=" + profile + "\r\nTEMPVAR=ignored\r\nLocalAppData=D:\\Cache\r\nTemp=C:\\Temp\r\n"
	prefix := []byte("mj-windows-storage\r\n")
	for _, unit := range utf16.Encode([]rune(env)) {
		prefix = binary.LittleEndian.AppendUint16(prefix, unit)
	}
	const c = "mj-volume=C:\r\nTotal free bytes : 42,949,672,960 ( 40.0 GB)\r\nTotal bytes : 100,000,000,000 ( 93.1 GB)\r\nTotal quota free bytes : 42,949,672,960 ( 40.0 GB)\r\nUnavailable bytes : 0\r\n"
	const d = "mj-volume=d:\r\nOctets libres : 42\u202f949\u202f672\u202f960 (40,0 Go)\r\nOctets totaux : 100.000.000.000\r\nOctets disponibles : 1 024\r\n"
	const extra = "mj-drives=C:E:\r\n"
	const e = "mj-volume=E:\r\nFree : 40000000000\r\nTotal : 90000000000\r\nAvailable : 40000000000\r\n"
	const end = "mj-end\r\n"
	home, fs := ParseStorageLines(append(prefix, extra+d+c+c+e+end...))
	if home == nil || *home != profile || len(fs) != 3 || fs[2].Mount != `E:\` || fs[0].Mount != `D:\` || fs[0].AvailableBytes != 1024 || !fs[0].QuotaLimited || fs[0].TotalBytes != 100_000_000_000 || fs[1].QuotaLimited || fs[1].AvailableBytes != 40<<30 {
		t.Fatalf("home %v, filesystems %+v", home, fs)
	}
	sampled := uint64(1)
	view := TargetStorageViewEvaluate("windows", home, fs, &sampled, func(*FilesystemSpace) *string { return nil }, nil)
	for path, want := range map[string]bool{`C:\Users\file`: false, `%TEMP%\file`: false, `D:\Cache\file`: true, `%LOCALAPPDATA%\file`: true} {
		if _, refused := view.RefuseWrite(path, 100<<20, "stage"); refused != want {
			t.Errorf("RefuseWrite(%q) refused=%t", path, refused)
		}
	}
	const empty = "mj-drives=\r\n"
	if _, fs := ParseStorageLines(append(prefix, empty+c+d+end...)); len(fs) != 2 {
		t.Fatalf("empty override list: %+v", fs)
	}
	for _, tail := range []string{
		extra + c + d + end, empty + c + d + e + end, extra + c + d + e, empty + c + end, empty + d + end,
		empty + c + "mj-volume=D:\r\nFree : 1\r\n" + end,
		empty + c + "mj-volume=D:\r\nFree : 1\r\nTotal : 2\r\nAvailable : 3\r\n" + end} {
		if home, fs := ParseStorageLines(append(prefix, tail...)); home != nil || fs != nil {
			t.Errorf("accepted incomplete or invalid probe %q", tail)
		}
	}
}
