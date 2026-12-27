#!/usr/bin/env bash
# The whole test suite of sshdeck-core.
#
#   bash scripts/test.sh [all|static|test|cross|consumer]
#
# Prints PASS/FAIL per lane and a lane's log only when it fails (VERBOSE=1
# streams everything). Logs stay in .test-logs/. Exit status: 0 all passed,
# 1 a lane failed, 2 unknown argument.
set -u

lanes="static test cross consumer"
case "${1:-all}" in
all) ;;
static | test | cross | consumer) lanes=$1 ;;
*)
	echo "usage: $0 [all|static|test|cross|consumer]" >&2
	exit 2
	;;
esac

repo=$(cd "$(dirname "$0")/.." && pwd) || exit 1
cd "$repo" || exit 1
logs=$repo/.test-logs
mkdir -p "$logs" || exit 1

# Read the Go environment before HOME moves: go env's own file lives there.
for v in GOCACHE GOMODCACHE GOPATH GOFLAGS GOPROXY; do
	value=$(go env "$v") || exit 1
	export "$v=$value"
done
export GOTOOLCHAIN=local

sandbox=$(mktemp -d "${TMPDIR:-/tmp}/sshdeck-core-test.XXXXXX") || exit 1
pids=()
cleanup() {
	for pid in ${pids[@]+"${pids[@]}"}; do
		kill "$pid" 2>/dev/null
	done
	rm -rf "$sandbox"
}
trap cleanup EXIT
trap 'exit 1' INT TERM

mkdir "$sandbox/home" "$sandbox/config" "$sandbox/state" || exit 1
export HOME=$sandbox/home XDG_CONFIG_HOME=$sandbox/config XDG_STATE_HOME=$sandbox/state
unset SSH_AUTH_SOCK SSH_AGENT_PID

lane_static() {
	local unformatted rc=0
	unformatted=$(gofmt -l .) || rc=1
	if [ -n "$unformatted" ]; then
		echo "gofmt needed:"
		echo "$unformatted"
		rc=1
	fi
	go vet ./... || rc=1
	go mod tidy -diff || rc=1
	return $rc
}

race=
if [ "$(go env CGO_ENABLED)" = 1 ] && command -v "$(go env CC)" >/dev/null 2>&1; then
	race=-race
fi

lane_test() {
	go test $race -count=1 -timeout 180s ./...
}

lane_cross() {
	local arch os rc=0
	for os in android linux darwin; do
		arch=arm64
		CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build ./... || rc=1
		CGO_ENABLED=0 GOOS=$os GOARCH=$arch go vet ./... || rc=1
	done
	return $rc
}

# A module outside the repository can import every package and use sshtest.
lane_consumer() {
	local dir=$sandbox/consumer
	mkdir "$dir" || return 1
	cat >"$dir/go.mod" <<MOD
module example.com/consumer

go 1.26.0

require github.com/holdemlab/sshdeck-core v0.0.0

replace github.com/holdemlab/sshdeck-core => "$repo"
MOD
	# the same checksums, so no checksum database is needed
	cp "$repo/go.sum" "$dir/go.sum" || return 1
	cat >"$dir/main.go" <<'GO'
package main

import (
	"fmt"

	"github.com/holdemlab/sshdeck-core/config"
	"github.com/holdemlab/sshdeck-core/i18n"
	"github.com/holdemlab/sshdeck-core/localshell"
	"github.com/holdemlab/sshdeck-core/session"
	"github.com/holdemlab/sshdeck-core/sshclient"
	"github.com/holdemlab/sshdeck-core/tunnel"
)

func main() {
	m := session.NewManager(session.Options{Secrets: sshclient.NewSecrets()})
	defer m.Shutdown()
	fmt.Println(config.DefaultSettings().Term, i18n.Current(), localshell.Supported(), tunnel.Local, m.List())
}
GO
	cat >"$dir/main_test.go" <<'GO'
package main

import (
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/holdemlab/sshdeck-core/config"
	"github.com/holdemlab/sshdeck-core/session"
	"github.com/holdemlab/sshdeck-core/sshclient"
	"github.com/holdemlab/sshdeck-core/sshtest"
)

func TestRunOneCommand(t *testing.T) {
	srv := sshtest.Start(t, &sshtest.Server{Passwords: map[string]string{"u": "pw"}})
	host, p, err := net.SplitHostPort(srv.Addr)
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(p)
	s := config.DefaultSettings()
	s.KnownHosts = filepath.Join(t.TempDir(), "known_hosts")
	s.UseAgent, s.Identities = false, nil

	m := session.NewManager(session.Options{})
	defer m.Shutdown()
	var out strings.Builder
	done := make(chan string, 1)
	_, err = m.Open(session.Spec{Kind: session.KindShell, Command: "uptime", Settings: s,
		Hops: []sshclient.Hop{{Name: "srv", Host: host, Port: port, User: "u"}}},
		session.ObserverFunc(func(e session.Event) {
			switch {
			case e.Kind == session.EventPrompt:
				answer := "pw"
				if e.Prompt.Echo {
					answer = "yes"
				}
				if err := m.Answer(e.Session, e.Prompt.ID, answer); err != nil {
					t.Error(err)
				}
			case e.Kind == session.EventOutput:
				out.Write(e.Data)
			case e.Kind == session.EventState && e.Info.State == session.StateClosed:
				done <- e.Info.Reason
			}
		}))
	if err != nil {
		t.Fatal(err)
	}
	select {
	case reason := <-done:
		if reason != "" || out.String() != "ran: uptime\r\n" {
			t.Fatalf("reason %q, output %q", reason, out.String())
		}
	case <-time.After(20 * time.Second):
		t.Fatal("timed out")
	}
}
GO
	cd "$dir" || return 1
	local rc=0
	{ GOFLAGS=-mod=mod go mod tidy && go vet ./... && go test -count=1 ./...; } || rc=1
	cd "$repo" || return 1
	return $rc
}

if [ -z "$race" ]; then
	case " $lanes " in
	*" test "*) echo "WARNING: no cgo or C compiler, tests run without -race" >&2 ;;
	esac
fi

run_lane() {
	if [ "${VERBOSE:-}" = 1 ]; then
		"lane_$1" 2>&1 | tee "$logs/$1.log"
		return "${PIPESTATUS[0]}"
	fi
	"lane_$1" >"$logs/$1.log" 2>&1
}

for lane in $lanes; do
	run_lane "$lane" &
	pids+=($!)
done

status=0
i=0
for lane in $lanes; do
	if wait "${pids[$i]}"; then
		echo "PASS $lane"
	else
		echo "FAIL $lane"
		[ "${VERBOSE:-}" = 1 ] || cat "$logs/$lane.log"
		status=1
	fi
	i=$((i + 1))
done
pids=()
exit $status
