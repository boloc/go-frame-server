package util

import (
	"testing"
	"time"
)

func TestFormatAndParseUTC(t *testing.T) {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	stored := time.Date(2026, 10, 22, 14, 40, 0, 0, loc)
	if got := FormatUTC(stored); got != "2026-10-22T06:40:00.000Z" {
		t.Fatalf("FormatUTC = %q", got)
	}
	if got := FormatUTC(time.Time{}); got != "" {
		t.Fatalf("zero FormatUTC = %q", got)
	}

	parsed, err := ParseUTC("2026-10-22T14:40:00+08:00")
	if err != nil || !parsed.Equal(stored) {
		t.Fatalf("ParseUTC RFC3339 = %v, %v", parsed, err)
	}
	if _, err := ParseUTC(""); err == nil {
		t.Fatal("empty string should fail")
	}
}

func TestUTCTimeJSONRoundTrip(t *testing.T) {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	original := UTCTime(time.Date(2026, 10, 22, 14, 40, 0, 0, loc))
	raw, err := original.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != `"2026-10-22T06:40:00.000Z"` {
		t.Fatalf("json = %s", raw)
	}

	var back UTCTime
	if err := back.UnmarshalJSON(raw); err != nil {
		t.Fatal(err)
	}
	if !back.Time().Equal(original.Time()) {
		t.Fatalf("round trip %s vs %s", back.Time(), original.Time())
	}

	var zero UTCTime
	nullBytes, err := zero.MarshalJSON()
	if err != nil || string(nullBytes) != "null" {
		t.Fatalf("zero marshal = %s, %v", nullBytes, err)
	}
	if err := back.UnmarshalJSON([]byte("null")); err != nil || !back.Time().IsZero() {
		t.Fatalf("null unmarshal = %v, %v", back.Time(), err)
	}
}
