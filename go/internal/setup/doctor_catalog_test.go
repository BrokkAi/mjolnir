// Port of the `#[cfg(test)] mod tests` of mj-setup/src/doctor/catalog.rs.

package setup

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

func catalogProfile(models ...string) core.HarnessProfile {
	profile := core.NewHarnessProfile(core.HarnessKindOpenCode, "/profiles/ds8bit")
	profile.Models = append([]string{}, models...)
	return profile
}

func catalogAdvertised(defaultModel string, values []string) core.ProfileConfig {
	models := []core.SessionConfigChoice{}
	for _, value := range values {
		models = append(models, core.SessionConfigChoice{Name: value, Value: value})
	}
	return core.ProfileConfig{
		Model:      &defaultModel,
		Models:     models,
		Efforts:    []core.SessionConfigChoice{},
		ObservedAt: 1,
	}
}

func catalogCheckOf(t *testing.T, models []string, advertised core.ProfileConfig) DoctorCheck {
	t.Helper()
	config := core.DefaultConfig()
	config.Profiles = map[string]core.HarnessProfile{"ds8bit": catalogProfile(models...)}
	read := CatalogsRead{Value: map[string]sessionruntime.Result[core.ProfileConfig]{
		"ds8bit": {Value: advertised},
	}}
	checks := CatalogChecks(&config, read)
	if len(checks) != 1 {
		t.Fatalf("%v", checks)
	}
	return checks[0]
}

func catalogOpenrouter(count int) core.ProfileConfig {
	values := []string{}
	for index := 0; index < count; index++ {
		values = append(values, fmt.Sprintf("openrouter/vendor/model-%d", index))
	}
	return catalogAdvertised("openrouter/vendor/model-0", values)
}

func TestALargeOpenrouterCatalogueWithoutAnAllowListWarnsWithTheLineToAdd(t *testing.T) {
	check := catalogCheckOf(t, nil, catalogOpenrouter(LargeCatalog+1))
	if check.Status != CheckStatusWarning {
		t.Fatalf("%v", check.Status)
	}
	if !strings.Contains(check.Detail, "51 models") {
		t.Fatal(check.Detail)
	}
	if !strings.Contains(check.Detail, "OpenRouter") {
		t.Fatal(check.Detail)
	}
	remediation := *check.Remediation
	if !strings.Contains(remediation, "`models = [\"openrouter/vendor/model-0\"]` under [profiles.ds8bit]") {
		t.Fatal(remediation)
	}
}

func TestACatalogueAtTheLimitOrWithAnAllowListIsReady(t *testing.T) {
	if got := catalogCheckOf(t, nil, catalogOpenrouter(LargeCatalog)).Status; got != CheckStatusReady {
		t.Fatalf("%v", got)
	}
	if got := catalogCheckOf(t, []string{"openrouter/vendor/model-0"}, catalogOpenrouter(300)).Status; got != CheckStatusReady {
		t.Fatalf("%v", got)
	}
}

func TestAnEntryTheProfileDoesNotAdvertiseWarns(t *testing.T) {
	check := catalogCheckOf(t, []string{"openrouter/vendor/model-0", "openrouter/vendor/typo"}, catalogOpenrouter(3))
	if check.Status != CheckStatusWarning {
		t.Fatalf("%v", check.Status)
	}
	if !strings.Contains(check.Detail, `"openrouter/vendor/typo"`) {
		t.Fatal(check.Detail)
	}
	if strings.Contains(check.Detail, "model-0") {
		t.Fatal(check.Detail)
	}
}

func TestACurrentModelOutsideTheAllowListWarns(t *testing.T) {
	check := catalogCheckOf(t, []string{"openrouter/vendor/model-1"}, catalogOpenrouter(3))
	if check.Status != CheckStatusWarning {
		t.Fatalf("%v", check.Status)
	}
	if !strings.Contains(check.Detail, `"openrouter/vendor/model-0"`) {
		t.Fatal(check.Detail)
	}
}

func TestACatalogueThatCouldNotBeReadStaysReady(t *testing.T) {
	config := core.DefaultConfig()
	config.Profiles = map[string]core.HarnessProfile{"ds8bit": catalogProfile()}
	for _, catalogs := range []Catalogs{
		CatalogsNotChecked{Value: "no Mjolnir daemon is running"},
		CatalogsRead{Value: map[string]sessionruntime.Result[core.ProfileConfig]{
			"ds8bit": {Err: errors.New("discovery is still running")},
		}},
	} {
		checks := CatalogChecks(&config, catalogs)
		if len(checks) != 1 {
			t.Fatalf("%v", checks)
		}
		if checks[0].Status != CheckStatusReady {
			t.Fatalf("%v", checks[0])
		}
		if !strings.Contains(checks[0].Detail, "Not checked") {
			t.Fatalf("%v", checks[0])
		}
	}
}
