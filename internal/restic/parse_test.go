package restic

import (
	"reflect"
	"testing"
	"time"
)

func TestParseLatestSnapshots(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	maxAge := 60 * 24 * time.Hour

	tests := []struct {
		name        string
		raw         string
		maxAge      time.Duration
		wantKept    []HostSnapshot
		wantSkipped []HostSnapshot
		wantErr     bool
	}{
		{
			name:   "grouped restic snapshots",
			maxAge: maxAge,
			raw: `[
				{
					"group_key": {"hostname": "alpha", "paths": null, "tags": null},
					"snapshots": [
						{"hostname": "alpha", "time": "2026-11-26T02:00:00Z"},
						{"hostname": "alpha", "time": "2026-11-27T02:00:00Z"}
					]
				},
				{
					"group_key": {"hostname": "retired"},
					"snapshots": [
						{"hostname": "retired", "time": "2026-08-01T02:00:00Z"}
					]
				}
			]`,
			wantKept: []HostSnapshot{
				{Hostname: "alpha", Time: time.Date(2026, 11, 27, 2, 0, 0, 0, time.UTC)},
			},
			wantSkipped: []HostSnapshot{
				{Hostname: "retired", Time: time.Date(2026, 8, 1, 2, 0, 0, 0, time.UTC)},
			},
		},
		{
			name:   "grouped snapshots fall back to group_key hostname",
			maxAge: maxAge,
			raw: `[
				{
					"group_key": {"hostname": "gamma"},
					"snapshots": [{"time": "2026-11-27T01:00:00Z"}]
				}
			]`,
			wantKept: []HostSnapshot{
				{Hostname: "gamma", Time: time.Date(2026, 11, 27, 1, 0, 0, 0, time.UTC)},
			},
		},
		{
			name:   "flat snapshot array",
			maxAge: maxAge,
			raw: `[
				{"hostname":"alpha","time":"2026-11-26T02:00:00Z"},
				{"hostname":"alpha","time":"2026-11-27T02:00:00Z"},
				{"hostname":"retired","time":"2026-08-01T02:00:00Z"}
			]`,
			wantKept: []HostSnapshot{
				{Hostname: "alpha", Time: time.Date(2026, 11, 27, 2, 0, 0, 0, time.UTC)},
			},
			wantSkipped: []HostSnapshot{
				{Hostname: "retired", Time: time.Date(2026, 8, 1, 2, 0, 0, 0, time.UTC)},
			},
		},
		{
			name:   "zero maxAge never expires snapshots",
			maxAge: 0,
			raw: `[
				{
					"group_key": {"hostname": "ancient"},
					"snapshots": [{"hostname": "ancient", "time": "2020-01-01T00:00:00Z"}]
				}
			]`,
			wantKept: []HostSnapshot{
				{Hostname: "ancient", Time: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)},
			},
		},
		{
			name:   "empty input returns empty",
			maxAge: maxAge,
			raw:    "   \n",
		},
		{
			name:   "null input returns empty",
			maxAge: maxAge,
			raw:    "null",
		},
		{
			name:   "empty array returns empty",
			maxAge: maxAge,
			raw:    "[]",
		},
		{
			name:    "non-empty array with empty object fails",
			maxAge:  maxAge,
			raw:     `[{}]`,
			wantErr: true,
		},
		{
			name:    "non-empty array with null element fails",
			maxAge:  maxAge,
			raw:     `[null]`,
			wantErr: true,
		},
		{
			name:    "grouped array with empty snapshots fails",
			maxAge:  maxAge,
			raw:     `[{"group_key":{"hostname":"alpha"},"snapshots":[]}]`,
			wantErr: true,
		},
		{
			name:    "grouped snapshot missing hostname fails",
			maxAge:  maxAge,
			raw:     `[{"group_key":{},"snapshots":[{"time":"2026-11-27T02:00:00Z"}]}]`,
			wantErr: true,
		},
		{
			name:    "grouped snapshot missing time fails",
			maxAge:  maxAge,
			raw:     `[{"group_key":{"hostname":"alpha"},"snapshots":[{"hostname":"alpha"}]}]`,
			wantErr: true,
		},
		{
			name:    "flat snapshot missing time fails",
			maxAge:  maxAge,
			raw:     `[{"hostname":"alpha"}]`,
			wantErr: true,
		},
		{
			name:    "invalid JSON fails",
			maxAge:  maxAge,
			raw:     `{not-an-array}`,
			wantErr: true,
		},
		{
			name:    "non-object element fails",
			maxAge:  maxAge,
			raw:     `[123]`,
			wantErr: true,
		},
		{
			name:    "mixed valid flat and null element fails",
			maxAge:  maxAge,
			raw:     `[{"hostname":"alpha","time":"2026-11-27T02:00:00Z"}, null]`,
			wantErr: true,
		},
		{
			name:    "mixed valid flat and missing hostname fails",
			maxAge:  maxAge,
			raw:     `[{"hostname":"alpha","time":"2026-11-27T02:00:00Z"}, {"time":"2026-11-27T03:00:00Z"}]`,
			wantErr: true,
		},
		{
			name:    "mixed valid flat and missing time fails",
			maxAge:  maxAge,
			raw:     `[{"hostname":"alpha","time":"2026-11-27T02:00:00Z"}, {"hostname":"beta"}]`,
			wantErr: true,
		},
		{
			name:    "mixed valid grouped and null inner snapshot fails",
			maxAge:  maxAge,
			raw:     `[{"group_key":{"hostname":"alpha"},"snapshots":[{"hostname":"alpha","time":"2026-11-27T02:00:00Z"}, null]}]`,
			wantErr: true,
		},
		{
			name:    "mixed valid grouped and malformed inner snapshot fails",
			maxAge:  maxAge,
			raw:     `[{"group_key":{"hostname":"alpha"},"snapshots":[{"hostname":"alpha","time":"2026-11-27T02:00:00Z"}, {"hostname":"alpha"}]}]`,
			wantErr: true,
		},
		{
			name:    "mixed valid grouped and empty group fails",
			maxAge:  maxAge,
			raw:     `[{"group_key":{"hostname":"alpha"},"snapshots":[{"hostname":"alpha","time":"2026-11-27T02:00:00Z"}]}, {"group_key":{"hostname":"beta"},"snapshots":[]}]`,
			wantErr: true,
		},
		{
			name:    "grouped entry with non-object inner snapshot fails",
			maxAge:  maxAge,
			raw:     `[{"group_key":{"hostname":"alpha"},"snapshots":[123]}]`,
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			kept, skipped, err := ParseLatestSnapshots([]byte(tc.raw), now, tc.maxAge)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err=%v wantErr=%v", err, tc.wantErr)
			}
			if tc.wantErr {
				return
			}
			if !reflect.DeepEqual(kept, tc.wantKept) {
				t.Fatalf("kept=%+v want=%+v", kept, tc.wantKept)
			}
			if !reflect.DeepEqual(skipped, tc.wantSkipped) {
				t.Fatalf("skipped=%+v want=%+v", skipped, tc.wantSkipped)
			}
		})
	}
}

func TestParseLockIDs(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		want    []string
		wantErr bool
	}{
		{name: "plain lines", raw: "abc123\nDEF456\n", want: []string{"abc123", "DEF456"}},
		{name: "plain lines with blanks", raw: "\nabc123\n\n  def456  \n", want: []string{"abc123", "def456"}},
		{name: "json array", raw: `["abc123","def456"]`, want: []string{"abc123", "def456"}},
		{name: "empty json array", raw: `[]`, want: nil},
		{name: "json lines", raw: "\"abc123\"\n\"def456\"\n", want: []string{"abc123", "def456"}},
		{name: "empty", raw: "   \n", want: nil},
		{name: "null", raw: "null", want: nil},
		{name: "bad json array", raw: `["unterminated`, wantErr: true},
		{name: "bad json line", raw: "\"unterminated\n", wantErr: true},
		{name: "empty json array item", raw: `["abc123",""]`, wantErr: true},
		{name: "empty json line item", raw: "\"\"\n", wantErr: true},
		{name: "flag-like id in lines", raw: "--help\n", wantErr: true},
		{name: "flag-like id in array", raw: `["-v"]`, wantErr: true},
		{name: "garbage error line", raw: "Fatal: wrong password\n", wantErr: true},
		{name: "non-hex characters", raw: "abc123g\n", wantErr: true},
		{name: "json object", raw: `{"message":"error"}`, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseLockIDs([]byte(tc.raw))
			if (err != nil) != tc.wantErr {
				t.Fatalf("err=%v wantErr=%v", err, tc.wantErr)
			}
			if !tc.wantErr && !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
}

func TestParseLockInfo(t *testing.T) {
	ts := time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)
	tests := []struct {
		name    string
		id      string
		raw     string
		want    LockInfo
		wantErr bool
	}{
		{
			name: "valid exclusive lock",
			id:   "abcdef12",
			raw:  `{"time":"2026-11-27T10:00:00Z","exclusive":true,"hostname":"host1","username":"root","pid":1234}`,
			want: LockInfo{
				ID:        "abcdef12",
				Time:      ts,
				Exclusive: true,
				Hostname:  "host1",
				Username:  "root",
				PID:       1234,
			},
		},
		{name: "empty payload", id: "abcdef12", raw: "   ", wantErr: true},
		{name: "null payload", id: "abcdef12", raw: "null", wantErr: true},
		{name: "empty object", id: "abcdef12", raw: "{}", wantErr: true},
		{name: "missing time", id: "abcdef12", raw: `{"exclusive":true,"hostname":"host1"}`, wantErr: true},
		{name: "zero time", id: "abcdef12", raw: `{"time":"0001-01-01T00:00:00Z","exclusive":false}`, wantErr: true},
		{name: "invalid json", id: "abcdef12", raw: `{bad`, wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseLockInfo(tc.id, []byte(tc.raw))
			if (err != nil) != tc.wantErr {
				t.Fatalf("err=%v wantErr=%v", err, tc.wantErr)
			}
			if !tc.wantErr && !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %+v want %+v", got, tc.want)
			}
		})
	}
}

func TestEvaluateStaleLocks(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	locks := []LockInfo{
		{ID: "ex-fresh", Exclusive: true, Time: now.Add(-4*time.Hour + time.Second)},
		{ID: "ex-stale", Exclusive: true, Time: now.Add(-4 * time.Hour)},
		{ID: "sh-fresh", Exclusive: false, Time: now.Add(-8*time.Hour + time.Second)},
		{ID: "sh-stale", Exclusive: false, Time: now.Add(-8 * time.Hour)},
		{ID: "zero-time", Exclusive: true},
		{ID: "future", Exclusive: true, Time: now.Add(time.Hour)},
	}

	stale := EvaluateStaleLocks(locks, now, 4*time.Hour, 8*time.Hour)
	if len(stale) != 2 {
		t.Fatalf("expected 2 stale locks, got %+v", stale)
	}
	if stale[0].Lock.ID != "ex-stale" || stale[0].Age != 4*time.Hour {
		t.Fatalf("unexpected first stale lock: %+v", stale[0])
	}
	if stale[1].Lock.ID != "sh-stale" || stale[1].Age != 8*time.Hour {
		t.Fatalf("unexpected second stale lock: %+v", stale[1])
	}

	if got := EvaluateStaleLocks(locks, now, 0, 8*time.Hour); len(got) != 1 || got[0].Lock.ID != "sh-stale" {
		t.Fatalf("zero exclusiveMaxAge should skip exclusive locks, got %+v", got)
	}
	if got := EvaluateStaleLocks(locks, now, 4*time.Hour, -time.Minute); len(got) != 1 || got[0].Lock.ID != "ex-stale" {
		t.Fatalf("negative sharedMaxAge should skip shared locks, got %+v", got)
	}
	if got := EvaluateStaleLocks(locks, now, 0, 0); len(got) != 0 {
		t.Fatalf("non-positive thresholds must mark zero locks stale, got %+v", got)
	}
}

func TestParseVersion(t *testing.T) {
	tests := []struct {
		raw  string
		want string
	}{
		{"restic 0.17.3 compiled with go1.23.3 on linux/amd64\n", "0.17.3"},
		{"restic v0.17.3 compiled with go1.23.3\n", "v0.17.3"},
		{"restic 0.18.0-dev\r\nextra line", "0.18.0-dev"},
		{"0.16.4", "0.16.4"},
		{"v1.2.3", "v1.2.3"},
		{"Error: failed to execute", ""},
		{"restic version", ""},
		{"restic", ""},
		{"v", ""},
		{"V1.0.0", ""},
		{"   ", ""},
		{"", ""},
	}
	for _, tc := range tests {
		if got := ParseVersion([]byte(tc.raw)); got != tc.want {
			t.Errorf("ParseVersion(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}
