package core

import (
	"encoding/json"
	"testing"
)

// The enum is persisted both directly and behind Option fields.
func TestResumeQueueJSONParity(t *testing.T) {
	for _, tc := range []struct {
		value              string
		required, optional bool
	}{
		{`"start"`, true, true}, {`"discard"`, true, true}, {`"bogus"`, false, false}, {`""`, false, false}, {`123`, false, false}, {`null`, false, true},
	} {
		var required ResumeQueueDisposition
		if err := json.Unmarshal([]byte(tc.value), &required); (err == nil) != tc.required {
			t.Errorf("required %s: %v", tc.value, err)
		}
		var optional *ResumeQueueDisposition
		if err := json.Unmarshal([]byte(tc.value), &optional); (err == nil) != tc.optional {
			t.Errorf("optional %s: %v", tc.value, err)
		}
		if tc.value == `null` && optional != nil {
			t.Errorf("null option = %v", optional)
		}
	}
}
