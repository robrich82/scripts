package main

import "testing"

func TestConfirmed(t *testing.T) {
	for ans, want := range map[string]bool{
		"y": true, "Y": true, "yes": true, "YES": true, " Yes ": true,
		"": false, "n": false, "no": false, "ye": false, "yess": false, "y es": false, "yeſ": false,
	} {
		if got := confirmed(ans); got != want {
			t.Errorf("confirmed(%q) = %v, want %v", ans, got, want)
		}
	}
}
