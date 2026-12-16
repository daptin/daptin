package fieldtypes

import (
	"testing"
	"time"
)

func TestParseLocalDateTime(t *testing.T) {
	originalLocal := time.Local
	time.Local = time.FixedZone("IST", 5*60*60+30*60)
	t.Cleanup(func() { time.Local = originalLocal })

	for _, tc := range []struct{ input, utc string }{
		{"2026-12-14T11:23:27.490123Z", "2026-12-14T11:23:27.490123Z"},
		{"2026-12-14T11:23:27.490123+00:00", "2026-12-14T11:23:27.490123Z"},
		{"2026-12-14T16:53:27.490123+05:30", "2026-12-14T11:23:27.490123Z"},
		{"2026-12-14T16:53:27.490123", "2026-12-14T11:23:27.490123Z"},
	} {
		got, err := ParseLocalDateTime(tc.input)
		if err != nil || got.UTC().Format(time.RFC3339Nano) != tc.utc {
			t.Errorf("ParseLocalDateTime(%q) = %v, %v, want %s", tc.input, got, err, tc.utc)
		}
	}
}
