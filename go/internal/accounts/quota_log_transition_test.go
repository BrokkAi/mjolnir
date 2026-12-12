package accounts

import (
	"log/slog"
	"testing"
)

func TestReserveRefreshLogTransitions(t *testing.T) {
	shortfall := []ConnectedShortfall{{Usd: 1}}
	larger := []ConnectedShortfall{{Usd: 5}}
	for _, tc := range []struct {
		delta             float64
		current, previous []ConnectedShortfall
		want              slog.Level
	}{
		{0, nil, nil, slog.LevelDebug},
		{0, []ConnectedShortfall{}, nil, slog.LevelDebug},
		{0, shortfall, shortfall, slog.LevelDebug},
		{1, nil, nil, slog.LevelDebug},
		{2, nil, nil, slog.LevelInfo},
		{0, larger, shortfall, slog.LevelDebug},
		{0, shortfall, nil, slog.LevelInfo},
		{0, nil, shortfall, slog.LevelInfo},
	} {
		if got := reserveRefreshLevel(tc.delta, tc.current, tc.previous); got != tc.want {
			t.Fatalf("level %v, want %v", got, tc.want)
		}
	}
}
