package telemetry

import (
	"debug/elf"
	"debug/gosym"
	"debug/macho"
	"debug/pe"
	"encoding/binary"
	"os"
)

// crashSymbols reads only a trusted executable already verified by the caller.
// Use the linked text address. Go 1.27 leaves pcHeader's old textStart field empty.
func crashSymbols(image *os.File, goos, arch string) *gosym.Table {
	if image == nil || (arch != "amd64" && arch != "arm64") {
		return nil
	}
	var text uint64
	var data []byte
	var err error
	switch goos {
	case "linux":
		f, e := elf.NewFile(image)
		if e != nil || (arch == "amd64" && f.Machine != elf.EM_X86_64) || (arch == "arm64" && f.Machine != elf.EM_AARCH64) {
			return nil
		}
		code, lines := f.Section(".text"), f.Section(".gopclntab")
		if lines == nil {
			lines = f.Section(".data.rel.ro.gopclntab")
		}
		if code == nil || lines == nil {
			return nil
		}
		text = code.Addr
		data, err = lines.Data()
	case "darwin":
		f, e := macho.NewFile(image)
		if e != nil || (arch == "amd64" && f.Cpu != macho.CpuAmd64) || (arch == "arm64" && f.Cpu != macho.CpuArm64) {
			return nil
		}
		code, lines := f.Section("__text"), f.Section("__gopclntab")
		if code == nil || lines == nil {
			return nil
		}
		text = code.Addr
		data, err = lines.Data()
	case "windows":
		f, e := pe.NewFile(image)
		if e != nil || (arch == "amd64" && f.Machine != pe.IMAGE_FILE_MACHINE_AMD64) || (arch == "arm64" && f.Machine != pe.IMAGE_FILE_MACHINE_ARM64) {
			return nil
		}
		header, ok := f.OptionalHeader.(*pe.OptionalHeader64)
		code, ro := f.Section(".text"), f.Section(".rdata")
		if !ok || code == nil || ro == nil {
			return nil
		}
		text = header.ImageBase + uint64(code.VirtualAddress)
		data, err = ro.Data()
		if err == nil {
			data = peLineTable(data, arch)
		}
	default:
		return nil
	}
	if err != nil || len(data) == 0 {
		return nil
	}
	table, err := gosym.NewTable(nil, gosym.NewLineTable(data, text))
	if err != nil || len(table.Funcs) == 0 {
		return nil
	}
	return table
}

// Stripped PE images lack runtime.pclntab symbols. Look for the aligned
// runtime.pcHeader with internal/abi.Go120PCLnTabMagic and ordered offsets.
func peLineTable(data []byte, arch string) []byte {
	quantum := byte(1)
	if arch == "arm64" {
		quantum = 4
	}
	const headerSize = 72
	word := binary.LittleEndian.Uint64
scan:
	for ; len(data) >= headerSize; data = data[8:] {
		if binary.LittleEndian.Uint32(data) != 0xfffffff1 || data[4] != 0 || data[5] != 0 || data[6] != quantum || data[7] != 8 {
			continue
		}
		var end uint64 = headerSize
		for i := 32; i < headerSize; i += 8 {
			offset := word(data[i:])
			if offset < end || offset >= uint64(len(data)) {
				continue scan
			}
			end = offset
		}
		if n := word(data[8:]); n > 0 && n < (uint64(len(data))-end)/8 {
			return data
		}
	}
	return nil
}
