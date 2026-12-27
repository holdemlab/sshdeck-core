package session_test

import "github.com/holdemlab/sshdeck-core/tunnel"

// parseForward parses a tunnel spec known to be valid.
func parseForward(s string) tunnel.Spec {
	sp, err := tunnel.Parse(s)
	if err != nil {
		panic(err)
	}
	return sp
}
