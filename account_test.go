package main

import (
	"testing"
	"time"
)

func TestIsAdult(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, ecuador)
	for birth, want := range map[string]bool{
		"2008-12-28": true,
		"2008-12-29": false,
		"1990-01-01": true,
		"":           false,
		"28/12/2000": false,
	} {
		if got := isAdult(birth, now); got != want {
			t.Errorf("isAdult(%q) = %v, want %v", birth, got, want)
		}
	}
}
