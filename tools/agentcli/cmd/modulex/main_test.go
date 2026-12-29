package main

import (
	"slices"
	"testing"
)

func TestSplitFileList(t *testing.T) {
	tests := []struct {
		name string
		list string
		want []string
	}{
		{name: "single file", list: "a.go", want: []string{"a.go"}},
		{name: "spaces after commas", list: "a.go, b.go", want: []string{"a.go", "b.go"}},
		{name: "trailing comma", list: "a.go,", want: []string{"a.go"}},
		{name: "empty entries and padding", list: " a.go ,, b/c.go , ", want: []string{"a.go", "b/c.go"}},
		{name: "only separators", list: " , ,", want: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := splitFileList(tt.list); !slices.Equal(got, tt.want) {
				t.Errorf("splitFileList(%q) = %q, want %q", tt.list, got, tt.want)
			}
		})
	}
}
