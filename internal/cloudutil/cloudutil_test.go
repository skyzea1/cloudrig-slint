package cloudutil

import "testing"

func TestNormalizeRFC3339(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "valid with offset and fractional seconds",
			raw:  "2026-12-12T10:15:30.123-08:00",
			want: "2026-12-12T18:15:30Z",
		},
		{
			name: "valid with surrounding whitespace",
			raw:  "  2026-12-12T18:15:30Z  ",
			want: "2026-12-12T18:15:30Z",
		},
		{
			name: "empty string",
			raw:  "",
			want: "",
		},
		{
			name: "whitespace only",
			raw:  "   \t\n ",
			want: "",
		},
		{
			name: "unparseable string returns trimmed original",
			raw:  "  not-a-timestamp  ",
			want: "not-a-timestamp",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := NormalizeRFC3339(tc.raw); got != tc.want {
				t.Fatalf("NormalizeRFC3339(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestFormatList(t *testing.T) {
	tests := []struct {
		name  string
		items []string
		want  string
	}{
		{
			name:  "empty",
			items: nil,
			want:  "",
		},
		{
			name:  "single item",
			items: []string{"us-central1-a"},
			want:  "us-central1-a",
		},
		{
			name:  "two items",
			items: []string{"us-central1-a", "us-central1-b"},
			want:  "us-central1-a and us-central1-b",
		},
		{
			name:  "three items with Oxford comma",
			items: []string{"us-central1-a", "us-central1-b", "us-central1-c"},
			want:  "us-central1-a, us-central1-b, and us-central1-c",
		},
		{
			name:  "four items with Oxford comma",
			items: []string{"a", "b", "c", "d"},
			want:  "a, b, c, and d",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := FormatList(tc.items); got != tc.want {
				t.Fatalf("FormatList(%v) = %q, want %q", tc.items, got, tc.want)
			}
		})
	}
}

func TestGamesStorageName(t *testing.T) {
	if got := GamesStorageName("cloudrig-box"); got != "cloudrig-box-games" {
		t.Fatalf("GamesStorageName(%q) = %q, want %q", "cloudrig-box", got, "cloudrig-box-games")
	}
	if got := GamesStorageName("my-vm"); got != "my-vm-games" {
		t.Fatalf("GamesStorageName(%q) = %q, want %q", "my-vm", got, "my-vm-games")
	}
}
