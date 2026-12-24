// Port of mj-accounts/src/minimax_usage.rs.

// MiniMax M Plan subscription windows, read with the profile's API key.

package accounts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

const minimaxURL = "https://www.minimax.io/v1/token_plan/remains"

// minimaxResponse, minimaxBaseResponse and minimaxModelRemain are Rust's
// Response, BaseResponse and ModelRemain. Each decodes through
// core.SerdeDecodeStruct, so a missing member, a member given twice and null
// where serde wants a value fail as serde's derived Deserialize does; every
// member of a ModelRemain is optional (a pointer here).
type minimaxResponse struct {
	BaseResp     minimaxBaseResponse  `json:"base_resp"`
	ModelRemains []minimaxModelRemain `json:"model_remains"`
}

type minimaxBaseResponse struct {
	StatusCode int64 `json:"status_code"`
}

type minimaxModelRemain struct {
	ModelName                   *string `json:"model_name"`
	CurrentIntervalStatus       *int64  `json:"current_interval_status"`
	CurrentIntervalRemainingPct *uint8  `json:"current_interval_remaining_percent"`
	StartTime                   *int64  `json:"start_time"`
	EndTime                     *int64  `json:"end_time"`
	CurrentWeeklyStatus         *int64  `json:"current_weekly_status"`
	CurrentWeeklyRemainingPct   *uint8  `json:"current_weekly_remaining_percent"`
	WeeklyStartTime             *int64  `json:"weekly_start_time"`
	WeeklyEndTime               *int64  `json:"weekly_end_time"`
}

func (r *minimaxResponse) UnmarshalJSON(data []byte) error {
	type plain minimaxResponse
	return core.SerdeDecodeStruct(data, (*plain)(r), false)
}

func (r *minimaxBaseResponse) UnmarshalJSON(data []byte) error {
	type plain minimaxBaseResponse
	return core.SerdeDecodeStruct(data, (*plain)(r), false)
}

func (r *minimaxModelRemain) UnmarshalJSON(data []byte) error {
	type plain minimaxModelRemain
	return core.SerdeDecodeStruct(data, (*plain)(r), false)
}

// MinimaxUsageQuery asks the M Plan usage endpoint for the windows of the
// profile's MINIMAX_API_KEY.
func MinimaxUsageQuery(ctx context.Context, environment map[string]string) ([]wiretypes.QuotaWindow, error) {
	key, ok := core.LookupEnvironment(environment, "MINIMAX_API_KEY")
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
func parseMinimaxWindows(body []byte) ([]wiretypes.QuotaWindow, error) {
	var response minimaxResponse
	if err := json.Unmarshal(body, &response); err != nil {
		return nil, fmt.Errorf("decode MiniMax quota response: %w", err)
	}
	if response.BaseResp.StatusCode != 0 {
		return nil, fmt.Errorf("MiniMax quota service rejected the request (code %d)", response.BaseResp.StatusCode)
	}
	remains := response.ModelRemains
	// Prefer the shared general allowance if the API returns per-model rows too.
	var row *minimaxModelRemain
	for index := range remains {
		if remains[index].ModelName != nil && *remains[index].ModelName == "general" {
			row = &remains[index]
			break
		}
	}
	if row == nil && len(remains) > 0 {
		row = &remains[0]
	}
	if row == nil {
		return []wiretypes.QuotaWindow{}, nil
	}
	windows := []wiretypes.QuotaWindow{}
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
		{"5H", minimaxScope("minimax,!m4"), row.CurrentIntervalStatus, row.CurrentIntervalRemainingPct, row.StartTime, row.EndTime},
		{"Week", nil, row.CurrentWeeklyStatus, row.CurrentWeeklyRemainingPct, row.WeeklyStartTime, row.WeeklyEndTime},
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
		windows = append(windows, wiretypes.QuotaWindow{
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
