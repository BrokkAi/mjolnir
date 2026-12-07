// Port of mj-accounts/src/minimax_usage.rs.

// MiniMax M Plan subscription windows, read with the profile's API key.

package accounts

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/client"
)

const minimaxURL = "https://www.minimax.io/v1/token_plan/remains"

// minimaxModelRemain is one row of the response's `model_remains`: every
// member is optional, as Rust's derived struct has it.
type minimaxModelRemain struct {
	modelName                      *string
	currentIntervalStatus          *int64
	currentIntervalRemainingPct    *uint8
	startTime, endTime             *int64
	currentWeeklyStatus            *int64
	currentWeeklyRemainingPct      *uint8
	weeklyStartTime, weeklyEndTime *int64
}

// minimaxOptional reads a member as Rust's Option<T> does: absent and null
// are None, and a value of another type is an error.
func minimaxOptional[T any](object jsonvalue.Object, name string, read func(any) (T, bool)) (*T, error) {
	value, ok := object.Get(name)
	if !ok || value == nil {
		return nil, nil
	}
	decoded, ok := read(value)
	if !ok {
		return nil, fmt.Errorf("invalid type for field `%s`", name)
	}
	return &decoded, nil
}

// minimaxInt64 is serde_json's `Value::as_i64`: an integer that fits i64.
func minimaxInt64(value any) (int64, bool) {
	number, ok := value.(int64)
	return number, ok
}

func minimaxUint8(value any) (uint8, bool) {
	number, ok := value.(int64)
	if !ok || number < 0 || number > 255 {
		return 0, false
	}
	return uint8(number), true
}

func minimaxString(value any) (string, bool) {
	text, ok := value.(string)
	return text, ok
}

// decodeMinimaxRemain decodes a row as serde's derived Deserialize does: a
// JSON object, members matched by exact name, unknown members ignored.
func decodeMinimaxRemain(value any) (minimaxModelRemain, error) {
	object, ok := value.(jsonvalue.Object)
	if !ok {
		return minimaxModelRemain{}, errors.New("invalid type: expected struct ModelRemain")
	}
	var row minimaxModelRemain
	var err error
	if row.modelName, err = minimaxOptional(object, "model_name", minimaxString); err != nil {
		return row, err
	}
	if row.currentIntervalStatus, err = minimaxOptional(object, "current_interval_status", minimaxInt64); err != nil {
		return row, err
	}
	if row.currentIntervalRemainingPct, err = minimaxOptional(object, "current_interval_remaining_percent", minimaxUint8); err != nil {
		return row, err
	}
	if row.startTime, err = minimaxOptional(object, "start_time", minimaxInt64); err != nil {
		return row, err
	}
	if row.endTime, err = minimaxOptional(object, "end_time", minimaxInt64); err != nil {
		return row, err
	}
	if row.currentWeeklyStatus, err = minimaxOptional(object, "current_weekly_status", minimaxInt64); err != nil {
		return row, err
	}
	if row.currentWeeklyRemainingPct, err = minimaxOptional(object, "current_weekly_remaining_percent", minimaxUint8); err != nil {
		return row, err
	}
	if row.weeklyStartTime, err = minimaxOptional(object, "weekly_start_time", minimaxInt64); err != nil {
		return row, err
	}
	if row.weeklyEndTime, err = minimaxOptional(object, "weekly_end_time", minimaxInt64); err != nil {
		return row, err
	}
	return row, nil
}

// MinimaxUsageQuery asks the M Plan usage endpoint for the windows of the
// profile's MINIMAX_API_KEY.
func MinimaxUsageQuery(ctx context.Context, environment map[string]string) ([]client.QuotaWindow, error) {
	key, ok := environment["MINIMAX_API_KEY"]
	if !ok || strings.TrimSpace(key) == "" {
		return nil, errors.New("MiniMax M Plan quota needs MINIMAX_API_KEY in the profile environment; configure it from secrets.toml or export it and restart the daemon")
	}
	httpClient := &http.Client{
		Timeout: 8 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, minimaxURL, nil)
	if err != nil {
		return nil, errors.New("MiniMax quota request failed")
	}
	request.Header.Set("Authorization", "Bearer "+key)
	request.Header.Set("Content-Type", "application/json")
	response, err := httpClient.Do(request)
	if err != nil {
		if accountsIsTimeout(err) {
			return nil, errors.New("MiniMax quota request timed out")
		}
		return nil, errors.New("MiniMax quota request failed")
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusTooManyRequests {
		limited := &RateLimited{}
		if retryAfter, ok := RetryAfterHeader(response.Header); ok {
			limited.RetryAfter = &retryAfter
		}
		return nil, limited
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("MiniMax quota request returned HTTP %s", reqwestStatusDisplay(response.StatusCode))
	}
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, fmt.Errorf("read MiniMax quota response: %w", err)
	}
	return parseMinimaxWindows(body)
}

// parseMinimaxWindows reads the response's windows: the weekly one, and the
// five-hour one scoped to the models that count toward it.
func parseMinimaxWindows(body []byte) ([]client.QuotaWindow, error) {
	value, err := jsonvalue.Parse(body)
	if err != nil {
		return nil, fmt.Errorf("decode MiniMax quota response: %w", err)
	}
	object, ok := value.(jsonvalue.Object)
	if !ok {
		return nil, errors.New("decode MiniMax quota response: invalid type: expected struct Response")
	}
	base, present := object.Get("base_resp")
	if !present {
		return nil, errors.New("decode MiniMax quota response: missing field `base_resp`")
	}
	baseObject, ok := base.(jsonvalue.Object)
	if !ok {
		return nil, errors.New("decode MiniMax quota response: invalid type: expected struct BaseResponse")
	}
	statusValue, present := baseObject.Get("status_code")
	if !present {
		return nil, errors.New("decode MiniMax quota response: missing field `status_code`")
	}
	statusCode, ok := minimaxInt64(statusValue)
	if !ok {
		return nil, errors.New("decode MiniMax quota response: invalid type for field `status_code`")
	}
	remainsValue, present := object.Get("model_remains")
	if !present {
		return nil, errors.New("decode MiniMax quota response: missing field `model_remains`")
	}
	remainsList, ok := remainsValue.([]any)
	if !ok {
		return nil, errors.New("decode MiniMax quota response: invalid type: expected a sequence")
	}
	remains := make([]minimaxModelRemain, 0, len(remainsList))
	for _, entry := range remainsList {
		row, err := decodeMinimaxRemain(entry)
		if err != nil {
			return nil, fmt.Errorf("decode MiniMax quota response: %w", err)
		}
		remains = append(remains, row)
	}
	if statusCode != 0 {
		return nil, fmt.Errorf("MiniMax quota service rejected the request (code %d)", statusCode)
	}
	// Prefer the shared general allowance if the API returns per-model rows too.
	var row *minimaxModelRemain
	for index := range remains {
		if remains[index].modelName != nil && *remains[index].modelName == "general" {
			row = &remains[index]
			break
		}
	}
	if row == nil && len(remains) > 0 {
		row = &remains[0]
	}
	if row == nil {
		return []client.QuotaWindow{}, nil
	}
	windows := []client.QuotaWindow{}
	for _, window := range []struct {
		label   string
		scope   *string
		status  *int64
		percent *uint8
		start   *int64
		end     *int64
	}{
		// MiniMax's usage rules: M4 (and image and video models) count only
		// toward the weekly limit; every other model counts toward both.
		{"5H", minimaxScope("minimax,!m4"), row.currentIntervalStatus, row.currentIntervalRemainingPct, row.startTime, row.endTime},
		{"Week", nil, row.currentWeeklyStatus, row.currentWeeklyRemainingPct, row.weeklyStartTime, row.weeklyEndTime},
	} {
		if window.status == nil || *window.status == 3 {
			continue
		}
		if window.percent == nil {
			return nil, errors.New("MiniMax quota window is missing remaining percentage")
		}
		percent := *window.percent
		if percent > 100 {
			return nil, errors.New("MiniMax quota percentage exceeds 100")
		}
		if window.start == nil {
			return nil, errors.New("MiniMax quota window is missing start time")
		}
		if window.end == nil {
			return nil, errors.New("MiniMax quota window is missing end time")
		}
		start, end := *window.start, *window.end
		duration := end - start
		overflow := (start < 0 && end > 0 && duration < 0) || (start > 0 && end < 0 && duration > 0)
		if overflow || duration <= 0 {
			return nil, errors.New("invalid MiniMax quota window times")
		}
		reset := end / 1000
		durationSeconds := duration / 1000
		windows = append(windows, client.QuotaWindow{
			Label:                window.label,
			RemainingPercent:     &percent,
			DurationSeconds:      &durationSeconds,
			ModelScope:           window.scope,
			Resets:               FormatResetLocalSeconds(reset),
			ResetsAtEpochSeconds: &reset,
		})
	}
	return windows, nil
}

func minimaxScope(scope string) *string { return &scope }
