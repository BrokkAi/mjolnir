// Port of the serde `Serialize` forms of brokk-sessionwiki 0.34.30
// src/model.rs for Message and the tool data it carries: the standalone
// command's `--json` output. Mjolnir builds its own JSON from the fields, so
// only the tests call this.

package brokksessionwiki

import (
	"fmt"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"
)

// MarshalJSON writes the message as serde does: `tool` is left out when
// absent and `is_thought` when false.
func (m Message) MarshalJSON() ([]byte, error) {
	object := jsonvalue.Object{
		{Key: "role", Value: string(m.Role)},
		{Key: "text", Value: m.Text},
		{Key: "ts", Value: chronoTimestamp(m.Ts)},
	}
	if m.Tool != nil {
		object = append(object, jsonvalue.Member{Key: "tool", Value: toolEventJSON(m.Tool)})
	}
	if m.IsThought {
		object = append(object, jsonvalue.Member{Key: "is_thought", Value: true})
	}
	return jsonvalue.Marshal(object)
}

// chronoTimestamp is how chrono serializes an `Option<DateTime<Utc>>`: null,
// or ISO 8601 with a `Z` and as many fractional digits as the value needs (0,
// 3, 6 or 9).
func chronoTimestamp(ts *time.Time) any {
	if ts == nil {
		return nil
	}
	utc := ts.UTC()
	text := utc.Format("2006-01-02T15:04:05")
	switch nanos := utc.Nanosecond(); {
	case nanos == 0:
	case nanos%1_000_000 == 0:
		text += fmt.Sprintf(".%03d", nanos/1_000_000)
	case nanos%1_000 == 0:
		text += fmt.Sprintf(".%06d", nanos/1_000)
	default:
		text += fmt.Sprintf(".%09d", nanos)
	}
	return text + "Z"
}

func jsonOptionalString(value *string) any {
	if value == nil {
		return nil
	}
	return *value
}

func toolEventJSON(event ToolEvent) any {
	switch event := event.(type) {
	case *ToolEventPart:
		var part any
		switch p := event.Part.(type) {
		case ToolPartCall:
			part = jsonvalue.Object{{Key: "call", Value: jsonvalue.Object{
				{Key: "id", Value: jsonOptionalString(p.Call.ID)},
				{Key: "name", Value: p.Call.Name},
				{Key: "args", Value: p.Call.Args},
			}}}
		case ToolPartResult:
			part = jsonvalue.Object{{Key: "result", Value: jsonvalue.Object{
				{Key: "call_id", Value: jsonOptionalString(p.Result.CallID)},
				{Key: "text", Value: p.Result.Text},
				{Key: "is_error", Value: p.Result.IsError},
			}}}
		}
		return jsonvalue.Object{{Key: "kind", Value: "part"}, {Key: "value", Value: part}}
	case *ToolEventSummary:
		var isError, lines any
		if event.Summary.IsError != nil {
			isError = *event.Summary.IsError
		}
		if event.Summary.Lines != nil {
			lines = int64(*event.Summary.Lines)
		}
		return jsonvalue.Object{{Key: "kind", Value: "summary"}, {Key: "value", Value: jsonvalue.Object{
			{Key: "name", Value: event.Summary.Name},
			{Key: "args", Value: event.Summary.Args},
			{Key: "output", Value: jsonOptionalString(event.Summary.Output)},
			{Key: "is_error", Value: isError},
			{Key: "lines", Value: lines},
		}}}
	}
	return nil
}
