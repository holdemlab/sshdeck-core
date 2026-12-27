package localshell

import (
	"runtime"
	"testing"
)

func TestSupportedOn(t *testing.T) {
	for goos, want := range map[string]bool{
		"windows": false,
		"plan9":   false,
		"js":      false,
		"android": false,
		"linux":   true,
		"darwin":  true,
	} {
		if got := supportedOn(goos); got != want {
			t.Errorf("supportedOn(%q) = %v, want %v", goos, got, want)
		}
	}
	if Supported() != supportedOn(runtime.GOOS) {
		t.Errorf("Supported() = %v on %s", Supported(), runtime.GOOS)
	}
}
