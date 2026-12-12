package restic

import (
	"bytes"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestParseLatestSnapshots(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	maxAge := 60 * 24 * time.Hour
	exactCutoff := now.Add(-maxAge)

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
				{Hostname: "alpha", Time: time.Date(2026, 11, 27, 2, 0, 0, 0, time.UTC), Count: 2},
			},
			wantSkipped: []HostSnapshot{
				{Hostname: "retired", Time: time.Date(2026, 8, 1, 2, 0, 0, 0, time.UTC), Count: 1},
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
				{Hostname: "gamma", Time: time.Date(2026, 11, 27, 1, 0, 0, 0, time.UTC), Count: 1},
			},
		},
		{
			name:   "grouped snapshot whitespace hostname falls back to group_key hostname",
			maxAge: maxAge,
			raw: `[
				{
					"group_key": {"hostname": "gamma"},
					"snapshots": [{"hostname": "   ", "time": "2026-11-27T01:00:00Z"}]
				}
			]`,
			wantKept: []HostSnapshot{
				{Hostname: "gamma", Time: time.Date(2026, 11, 27, 1, 0, 0, 0, time.UTC), Count: 1},
			},
		},
		{
			name:   "snapshot hostname overrides group_key hostname",
			maxAge: maxAge,
			raw: `[
				{
					"group_key": {"hostname": "group-host"},
					"snapshots": [{"hostname": "snap-host", "time": "2026-11-27T01:00:00Z"}]
				}
			]`,
			wantKept: []HostSnapshot{
				{Hostname: "snap-host", Time: time.Date(2026, 11, 27, 1, 0, 0, 0, time.UTC), Count: 1},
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
				{Hostname: "alpha", Time: time.Date(2026, 11, 27, 2, 0, 0, 0, time.UTC), Count: 2},
			},
			wantSkipped: []HostSnapshot{
				{Hostname: "retired", Time: time.Date(2026, 8, 1, 2, 0, 0, 0, time.UTC), Count: 1},
			},
		},
		{
			name:   "exact cutoff kept and one nanosecond older skipped",
			maxAge: maxAge,
			raw: `[
				{"hostname":"at-cutoff","time":"` + exactCutoff.Format(time.RFC3339Nano) + `"},
				{"hostname":"before-cutoff","time":"` + exactCutoff.Add(-time.Nanosecond).Format(time.RFC3339Nano) + `"}
			]`,
			wantKept: []HostSnapshot{
				{Hostname: "at-cutoff", Time: exactCutoff, Count: 1},
			},
			wantSkipped: []HostSnapshot{
				{Hostname: "before-cutoff", Time: exactCutoff.Add(-time.Nanosecond), Count: 1},
			},
		},
		{
			name:   "multiple hosts sorted alphabetically in kept and skipped",
			maxAge: maxAge,
			raw: `[
				{"hostname":"zeta","time":"2026-11-27T02:00:00Z"},
				{"hostname":"alpha","time":"2026-11-27T01:00:00Z"},
				{"hostname":"old-z","time":"2026-07-01T00:00:00Z"},
				{"hostname":"old-a","time":"2026-07-02T00:00:00Z"}
			]`,
			wantKept: []HostSnapshot{
				{Hostname: "alpha", Time: time.Date(2026, 11, 27, 1, 0, 0, 0, time.UTC), Count: 1},
				{Hostname: "zeta", Time: time.Date(2026, 11, 27, 2, 0, 0, 0, time.UTC), Count: 1},
			},
			wantSkipped: []HostSnapshot{
				{Hostname: "old-a", Time: time.Date(2026, 7, 2, 0, 0, 0, 0, time.UTC), Count: 1},
				{Hostname: "old-z", Time: time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC), Count: 1},
			},
		},
		{
			name:   "future timestamp from clock skew is kept",
			maxAge: maxAge,
			raw:    `[{"hostname":"skewed","time":"2026-11-28T12:00:00Z"}]`,
			wantKept: []HostSnapshot{
				{Hostname: "skewed", Time: time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC), Count: 1},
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
				{Hostname: "ancient", Time: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC), Count: 1},
			},
		},
		{
			name:   "negative maxAge never expires snapshots",
			maxAge: -24 * time.Hour,
			raw:    `[{"hostname":"ancient","time":"2020-01-01T00:00:00Z"}]`,
			wantKept: []HostSnapshot{
				{Hostname: "ancient", Time: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC), Count: 1},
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
			name:    "trailing JSON tokens after array fail",
			maxAge:  maxAge,
			raw:     `[] extra`,
			wantErr: true,
		},
		{
			name:    "trailing JSON tokens after populated array fail",
			maxAge:  maxAge,
			raw:     `[{"hostname":"alpha","time":"2026-11-27T02:00:00Z"}] extra`,
			wantErr: true,
		},
		{
			name:    "trailing JSON tokens after null fail",
			maxAge:  maxAge,
			raw:     `null extra`,
			wantErr: true,
		},
		{
			name:    "flat snapshot whitespace-only hostname fails",
			maxAge:  maxAge,
			raw:     `[{"hostname":"   ","time":"2026-11-27T02:00:00Z"}]`,
			wantErr: true,
		},
		{
			name:    "grouped snapshot whitespace-only hostnames fail",
			maxAge:  maxAge,
			raw:     `[{"group_key":{"hostname":" \t "},"snapshots":[{"hostname":"   ","time":"2026-11-27T02:00:00Z"}]}]`,
			wantErr: true,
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
		{name: "plain CRLF lines", raw: "abc123\r\nDEF456\r\n", want: []string{"abc123", "DEF456"}},
		{name: "plain lines with blanks", raw: "\nabc123\n\n  def456  \n", want: []string{"abc123", "def456"}},
		{name: "json array", raw: `["abc123","def456"]`, want: []string{"abc123", "def456"}},
		{name: "empty json array", raw: `[]`, want: nil},
		{name: "json lines", raw: "\"abc123\"\n\"def456\"\n", want: []string{"abc123", "def456"}},
		{name: "json CRLF lines", raw: "\"abc123\"\r\n\"def456\"\r\n", want: []string{"abc123", "def456"}},
		{name: "empty", raw: "   \n", want: nil},
		{name: "null", raw: "null", want: nil},
		{name: "trailing tokens after json array", raw: `["abc123"] extra`, wantErr: true},
		{name: "trailing tokens after empty array", raw: `[] extra`, wantErr: true},
		{name: "trailing tokens after json line", raw: "\"abc123\" extra\n", wantErr: true},
		{name: "trailing tokens after null", raw: "null extra", wantErr: true},
		{name: "null element in json array", raw: `["abc123", null]`, wantErr: true},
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
		{
			name: "valid shared lock",
			id:   "fedcba98",
			raw:  `{"time":"2026-11-27T10:00:00Z","exclusive":false,"hostname":"host2","username":"backup","pid":42}`,
			want: LockInfo{
				ID:        "fedcba98",
				Time:      ts,
				Exclusive: false,
				Hostname:  "host2",
				Username:  "backup",
				PID:       42,
			},
		},
		{
			name: "non-UTC timezone offset",
			id:   "01234567",
			raw:  `{"time":"2026-11-27T12:00:00+02:00","exclusive":true,"hostname":"host3","username":"ops","pid":99}`,
			want: LockInfo{
				ID:        "01234567",
				Time:      ts,
				Exclusive: true,
				Hostname:  "host3",
				Username:  "ops",
				PID:       99,
			},
		},
		{name: "empty payload", id: "abcdef12", raw: "   ", wantErr: true},
		{name: "null payload", id: "abcdef12", raw: "null", wantErr: true},
		{name: "trailing JSON tokens", id: "abcdef12", raw: `{"time":"2026-11-27T10:00:00Z"} extra`, wantErr: true},
		{name: "trailing tokens after null", id: "abcdef12", raw: "null extra", wantErr: true},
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
			if tc.wantErr {
				return
			}
			if !got.Time.Equal(tc.want.Time) {
				t.Fatalf("time got %v want %v", got.Time, tc.want.Time)
			}
			got.Time = tc.want.Time
			if !reflect.DeepEqual(got, tc.want) {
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
		{ID: "extreme-past", Exclusive: true, Time: time.Date(1700, 1, 1, 0, 0, 0, 0, time.UTC)},
		{ID: "extreme-future", Exclusive: true, Time: time.Date(2500, 1, 1, 0, 0, 0, 0, time.UTC)},
	}

	stale := EvaluateStaleLocks(locks, now, 4*time.Hour, 8*time.Hour)
	if len(stale) != 3 {
		t.Fatalf("expected 3 stale locks, got %+v", stale)
	}
	if stale[0].Lock.ID != "ex-stale" || stale[0].Age != 4*time.Hour {
		t.Fatalf("unexpected first stale lock: %+v", stale[0])
	}
	if stale[1].Lock.ID != "sh-stale" || stale[1].Age != 8*time.Hour {
		t.Fatalf("unexpected second stale lock: %+v", stale[1])
	}
	if stale[2].Lock.ID != "extreme-past" || stale[2].Age != time.Duration(math.MaxInt64) {
		t.Fatalf("unexpected third stale lock: %+v", stale[2])
	}

	if got := EvaluateStaleLocks(locks, now, 0, 8*time.Hour); len(got) != 1 || got[0].Lock.ID != "sh-stale" {
		t.Fatalf("zero exclusiveMaxAge should skip exclusive locks, got %+v", got)
	}
	if got := EvaluateStaleLocks(locks, now, 4*time.Hour, -time.Minute); len(got) != 2 || got[0].Lock.ID != "ex-stale" || got[1].Lock.ID != "extreme-past" {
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
		{"RESTIC 0.17.3\n", "0.17.3"},
		{"Restic v0.18.1 compiled with go1.24\n", "v0.18.1"},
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

func TestSummarizeLocks(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

	t.Run("empty lock slice returns zeros", func(t *testing.T) {
		got := SummarizeLocks(nil, now)
		if got != (LockSummary{}) {
			t.Fatalf("SummarizeLocks(nil) = %+v, want zero value", got)
		}
	})

	t.Run("separates shared and exclusive locks and clamps future timestamps", func(t *testing.T) {
		locks := []LockInfo{
			{ID: "1", Exclusive: false, Time: now.Add(-10 * time.Minute)},
			{ID: "2", Exclusive: false, Time: now.Add(-90 * time.Minute)},
			{ID: "3", Exclusive: true, Time: now.Add(-5 * time.Minute)},
			{ID: "4", Exclusive: true, Time: now.Add(2 * time.Minute)},
		}
		got := SummarizeLocks(locks, now)
		want := LockSummary{
			SharedCount:           2,
			ExclusiveCount:        2,
			OldestSharedAgeSec:    5400,
			OldestExclusiveAgeSec: 300,
		}
		if got != want {
			t.Fatalf("SummarizeLocks() = %+v, want %+v", got, want)
		}
	})
}

func TestParseBackupSummary(t *testing.T) {
	t.Run("parses human-readable restic 0.16+ output", func(t *testing.T) {
		raw := `open repository
Files:           3 new,     2 changed,   120 unmodified
Dirs:            1 new,     0 changed,    15 unmodified
Added to the repository: 1.500 MiB (512.000 KiB stored)

processed 125 files, 2.000 GiB in 0:05
snapshot 1234abcd saved
`
		got, ok := ParseBackupSummary([]byte(raw))
		if !ok {
			t.Fatalf("expected valid backup summary")
		}
		if got.FilesNew != 3 || got.FilesChanged != 2 || got.FilesTotal != 125 {
			t.Fatalf("unexpected file counts: %+v", got)
		}
		if got.BytesAdded != 1572864 {
			t.Fatalf("BytesAdded = %v, want 1572864", got.BytesAdded)
		}
		if got.BytesTotal != 2147483648 {
			t.Fatalf("BytesTotal = %v, want 2147483648", got.BytesTotal)
		}
	})

	t.Run("parses older restic human-readable output", func(t *testing.T) {
		raw := `Files: 0 new, 1 changed, 4 unmodified
Added to the repo: 512 B
processed 5 files, 10.000 KiB in 0:01
`
		got, ok := ParseBackupSummary([]byte(raw))
		if !ok {
			t.Fatalf("expected valid backup summary")
		}
		if got.FilesNew != 0 || got.FilesChanged != 1 || got.FilesTotal != 5 || got.BytesAdded != 512 || got.BytesTotal != 10240 {
			t.Fatalf("unexpected summary: %+v", got)
		}
	})

	t.Run("parses JSON summary line", func(t *testing.T) {
		raw := "{\"message_type\":\"status\",\"percent_done\":0.5}\n{\"message_type\":\"summary\",\"files_new\":4,\"files_changed\":2,\"files_unmodified\":10,\"total_files_processed\":16,\"data_added\":4096,\"total_bytes_processed\":65536}\n"
		got, ok := ParseBackupSummary([]byte(raw))
		if !ok {
			t.Fatalf("expected valid JSON summary")
		}
		if got.FilesNew != 4 || got.FilesChanged != 2 || got.FilesTotal != 16 || got.BytesAdded != 4096 || got.BytesTotal != 65536 {
			t.Fatalf("unexpected JSON summary: %+v", got)
		}
	})

	t.Run("returns false when no summary lines exist", func(t *testing.T) {
		if _, ok := ParseBackupSummary([]byte("no summary here\n")); ok {
			t.Fatalf("expected ok=false for unrelated output")
		}
	})

	t.Run("skips lines larger than 1 MiB without losing subsequent summary", func(t *testing.T) {
		hugeLine := strings.Repeat("x", 1024*1024+128) + "\n"
		raw := hugeLine +
			"Files: 1 new, 2 changed, 3 unmodified\n" +
			"Added to the repository: 4.000 KiB (2.000 KiB stored)\n" +
			"processed 6 files, 16.000 KiB in 0:01\n"
		got, ok := ParseBackupSummary([]byte(raw))
		if !ok {
			t.Fatalf("expected valid summary after oversized line")
		}
		if got.FilesNew != 1 || got.FilesChanged != 2 || got.FilesTotal != 6 || got.BytesAdded != 4096 || got.BytesTotal != 16384 {
			t.Fatalf("unexpected summary after oversized line: %+v", got)
		}
	})

	t.Run("ignores non-finite file counts in processed line", func(t *testing.T) {
		for _, line := range []string{
			"processed +Inf files, 10 B in 0:01\n",
			"processed NaN files, 10 B in 0:01\n",
		} {
			got, ok := ParseBackupSummary([]byte(line))
			if !ok {
				t.Fatalf("expected byte count to remain valid for %q", line)
			}
			if got.FilesTotal != 0 || got.hasFiles {
				t.Fatalf("expected non-finite file count to be ignored for %q, got %+v", line, got)
			}
			if got.BytesTotal != 10 {
				t.Fatalf("BytesTotal = %v, want 10 for %q", got.BytesTotal, line)
			}
		}
	})
}

func TestBackupSummaryObserver(t *testing.T) {
	var out bytes.Buffer
	obs := NewBackupSummaryObserver(&out)

	chunks := []string{
		strings.Repeat("x", maxSummaryLineBytes+10) + "\n",
		"Files: 2 new, 3 ",
		"changed, 5 unmodified\n",
		"Added to the repository: 2.000 KiB (1.000 KiB stored)\n",
		"processed 10 files, 1.000 MiB in 0:01",
	}
	for _, c := range chunks {
		n, err := obs.Write([]byte(c))
		if err != nil || n != len(c) {
			t.Fatalf("Write(%q) got (%d, %v)", c, n, err)
		}
	}
	if out.String() != strings.Join(chunks, "") {
		t.Fatalf("observer altered forwarded output")
	}
	got, ok := obs.Summary()
	if !ok {
		t.Fatalf("expected valid summary from chunked writes")
	}
	if got.FilesNew != 2 || got.FilesChanged != 3 || got.FilesTotal != 10 || got.BytesAdded != 2048 || got.BytesTotal != 1048576 {
		t.Fatalf("unexpected observed summary: %+v", got)
	}
}
