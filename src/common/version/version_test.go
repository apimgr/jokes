package version

import "testing"

func TestEffective(t *testing.T) {
	for _, test := range []struct {
		version  string
		commit   string
		fallback string
		want     string
	}{
		{"1.2.3", "abc", "dev", "1.2.3"},
		{"devel", "abc", "dev", "abc"},
		{"", "N/A", "dev", "dev"},
		{"", "", "", "dev"},
	} {
		if got := Effective(test.version, test.commit, test.fallback); got != test.want {
			t.Errorf("Effective(%q,%q,%q) = %q, want %q", test.version, test.commit, test.fallback, got, test.want)
		}
	}
}

func TestCommitAndBuildDate(t *testing.T) {
	if Commit(" ") != "N/A" || Commit(" abc ") != "abc" {
		t.Fatal("Commit did not normalize empty and populated values")
	}
	if got := BuildDate("", "1"); got != "1970-01-01T00:00:01Z" {
		t.Fatalf("BuildDate(epoch) = %q", got)
	}
	if got := BuildDate("fallback", "invalid"); got != "fallback" {
		t.Fatalf("BuildDate(fallback) = %q", got)
	}
	if got := BuildDate("", "invalid"); got != "N/A" {
		t.Fatalf("BuildDate(empty) = %q", got)
	}
}
