package review

import "testing"

func TestFirstProtectedMatch(t *testing.T) {
	patterns := []string{"go.mod", "[unclosed", "docs/**/*.md", ".github/workflows/*.yml"}
	tests := []struct {
		file    string
		want    string
		matched bool
	}{
		{file: "go.mod", want: "go.mod", matched: true},
		{file: "kafka/go.mod", matched: false},
		{file: "docs/a/b/c.md", want: "docs/**/*.md", matched: true},
		{file: "docs/x.md", want: "docs/**/*.md", matched: true},
		{file: ".github/workflows/ci.yml", want: ".github/workflows/*.yml", matched: true},
		{file: ".github/workflows/sub/ci.yml", matched: false},
		{file: "[unclosed", matched: false},
	}
	for _, tt := range tests {
		t.Run(tt.file, func(t *testing.T) {
			got, ok := FirstProtectedMatch(patterns, tt.file)
			if got != tt.want || ok != tt.matched {
				t.Fatalf("FirstProtectedMatch(%q) = %q, %v; want %q, %v", tt.file, got, ok, tt.want, tt.matched)
			}
		})
	}
	if _, ok := FirstProtectedMatch(nil, "go.mod"); ok {
		t.Fatal("no patterns must never match")
	}
}
