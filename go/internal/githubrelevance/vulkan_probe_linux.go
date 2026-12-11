package githubrelevance

import (
	"encoding/binary"
	"fmt"
	"strings"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

type gpuAdapter struct {
	Name string
	Type int
}

type vkApplicationInfo struct {
	SType                     uint32
	Next                      uintptr
	Name                      uintptr
	AppVersion                uint32
	Engine                    uintptr
	EngineVersion, APIVersion uint32
}
type vkInstanceCreateInfo struct {
	SType          uint32
	Next           uintptr
	Flags          uint32
	App            *vkApplicationInfo
	Layers         uint32
	LayerNames     uintptr
	Extensions     uint32
	ExtensionNames uintptr
}

var probeHardwareAdapters = sync.OnceValues(func() ([]gpuAdapter, error) {
	lib, err := purego.Dlopen("libvulkan.so.1", purego.RTLD_NOW|purego.RTLD_LOCAL)
	if err != nil {
		return nil, fmt.Errorf("load Vulkan: %w", err)
	}
	defer func() { _ = purego.Dlclose(lib) }()
	symbols := make([]uintptr, 4)
	for i, name := range []string{"vkCreateInstance", "vkEnumeratePhysicalDevices", "vkGetPhysicalDeviceProperties", "vkDestroyInstance"} {
		symbols[i], err = purego.Dlsym(lib, name)
		if err != nil {
			return nil, fmt.Errorf("Vulkan %s: %w", name, err)
		}
	}
	var create func(*vkInstanceCreateInfo, uintptr, *uintptr) int32
	var enumerate func(uintptr, *uint32, *uintptr) int32
	var properties func(uintptr, unsafe.Pointer)
	var destroy func(uintptr, uintptr)
	purego.RegisterFunc(&create, symbols[0])
	purego.RegisterFunc(&enumerate, symbols[1])
	purego.RegisterFunc(&properties, symbols[2])
	purego.RegisterFunc(&destroy, symbols[3])
	app := vkApplicationInfo{APIVersion: 1<<22 | 1<<12}
	cfg := vkInstanceCreateInfo{SType: 1, App: &app}
	var instance uintptr
	if result := create(&cfg, 0, &instance); result != 0 {
		return nil, fmt.Errorf("vkCreateInstance failed: %d", result)
	}
	defer destroy(instance, 0)
	var count uint32
	if result := enumerate(instance, &count, nil); result != 0 {
		return nil, fmt.Errorf("vkEnumeratePhysicalDevices failed: %d", result)
	}
	if count == 0 {
		return nil, fmt.Errorf("no Vulkan physical devices")
	}
	devices := make([]uintptr, count)
	if result := enumerate(instance, &count, &devices[0]); result != 0 {
		return nil, fmt.Errorf("vkEnumeratePhysicalDevices failed: %d", result)
	}
	var adapters []gpuAdapter
	for _, device := range devices[:count] {
		var storage [103]uint64
		p := unsafe.Slice((*byte)(unsafe.Pointer(&storage[0])), 824)
		properties(device, unsafe.Pointer(&storage[0]))
		version := binary.NativeEndian.Uint32(p[:4])
		typ := binary.NativeEndian.Uint32(p[16:20])
		if version >= 1<<22|1<<12 && typ >= 1 && typ <= 3 {
			adapters = append(adapters, gpuAdapter{Name: strings.TrimRight(strings.SplitN(string(p[20:276]), "\x00", 2)[0], " "), Type: int(typ)})
		}
	}
	if len(adapters) == 0 {
		return nil, fmt.Errorf("no Vulkan 1.1 hardware GPU found")
	}
	return adapters, nil
})
