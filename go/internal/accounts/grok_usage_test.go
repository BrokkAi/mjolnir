package accounts

import (
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"
)

func TestGrokAccountUsageParse(t *testing.T) {
	parse := func(raw string) (GrokUsageReport, error) {
		t.Helper()
		result, err := jsonvalue.Parse([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		return GrokAccountUsageParse(result)
	}
	for _, tc := range []struct {
		raw, label string
		used       float64
	}{
		{`{"kind":"planUsage","period":"weekly","usedPercent":23.5,"resetsAtMs":1893456000999}`, "Week", 23.5},
		{`{"kind":"planUsage","period":"monthly","usedPercent":101,"resetsAtMs":1893456000000.0}`, "Month", 100},
	} {
		r, err := parse(tc.raw)
		if err != nil || r.PeriodLabel != tc.label || r.UsedPercent != tc.used || r.ResetsAt == nil || *r.ResetsAt != 1893456000 {
			t.Errorf("%s: %+v, %v", tc.raw, r, err)
		}
	}
	for _, raw := range []string{
		`{"kind":"planUsage","period":"weekly","partialFailure":"unavailable"}`,
		`{"kind":"planUsage","period":"monthly","usedPercent":null}`,
		`{"kind":"planUsage","usedPercent":0}`,
		`{"kind":"managedByTeam"}`, `{"kind":"spend","usedCents":25,"limitCents":100,"onDemandOnly":true}`,
		`{"kind":"apiKey"}`, `{"kind":"modelEndpoint"}`, `{"kind":"noBillingData"}`,
	} {
		if _, err := parse(raw); err != (GrokUsageError{Kind: GrokUsageErrorNoData}) {
			t.Errorf("%s: %v", raw, err)
		}
	}
	for _, raw := range []string{
		`{}`,
		`{"kind":1}`,
		`{"kind":"future"}`,
		`{"kind":"planUsage","period":"daily","usedPercent":10}`,
		`{"kind":"planUsage","period":7,"usedPercent":10}`,
	} {
		_, err := parse(raw)
		if e, ok := err.(GrokUsageError); !ok || e.Kind != GrokUsageErrorProtocol {
			t.Errorf("%s: %v", raw, err)
		}
	}
}
