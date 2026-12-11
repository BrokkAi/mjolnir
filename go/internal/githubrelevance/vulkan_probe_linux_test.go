package githubrelevance

import (
	"os"
	"os/exec"
	"testing"
)

func TestVulkanProbeExcludesSoftware(t *testing.T) {
	if os.Getenv("MJ_VULKAN_PROBE_CHILD") == "1" {
		adapters, err := probeHardwareAdapters()
		if err == nil || len(adapters) != 0 {
			t.Fatalf("software adapter accepted: %v, %v", adapters, err)
		}
		return
	}
	const icd = "/usr/share/vulkan/icd.d/lvp_icd.json"
	if _, err := os.Stat(icd); err != nil {
		t.Skip("lavapipe ICD unavailable")
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestVulkanProbeExcludesSoftware$")
	cmd.Env = append(os.Environ(), "MJ_VULKAN_PROBE_CHILD=1", "VK_ICD_FILENAMES="+icd)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("probe child: %v\n%s", err, output)
	}
}
