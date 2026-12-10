package cli

import (
	"syscall"
	"unsafe"
)

var getUserPreferredUILanguages = syscall.NewLazyDLL("kernel32.dll").NewProc("GetUserPreferredUILanguages")

// muiLanguageName asks for BCP 47 names (`fr-FR`) rather than numeric ids.
const muiLanguageName = 0x8

// SystemLocales is the display languages Windows prefers for this person,
// best first: Windows has no LANG, so this is where a language is chosen.
func SystemLocales() []string {
	var count, size uint32
	// The first call says how large the list is.
	if ok, _, _ := getUserPreferredUILanguages.Call(muiLanguageName, uintptr(unsafe.Pointer(&count)), 0, uintptr(unsafe.Pointer(&size))); ok == 0 || size == 0 {
		return nil
	}
	buffer := make([]uint16, size)
	if ok, _, _ := getUserPreferredUILanguages.Call(muiLanguageName, uintptr(unsafe.Pointer(&count)), uintptr(unsafe.Pointer(&buffer[0])), uintptr(unsafe.Pointer(&size))); ok == 0 {
		return nil
	}
	// A list of null-terminated names ended by an empty one.
	var locales []string
	start := 0
	for index, unit := range buffer {
		if unit != 0 {
			continue
		}
		if index == start {
			break
		}
		locales = append(locales, syscall.UTF16ToString(buffer[start:index]))
		start = index + 1
	}
	return locales
}
