# sshdeck-core

[![CI](https://github.com/holdemlab/sshdeck-core/actions/workflows/ci.yml/badge.svg)](https://github.com/holdemlab/sshdeck-core/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/holdemlab/sshdeck-core)](https://github.com/holdemlab/sshdeck-core/releases)
[![Go Reference](https://pkg.go.dev/badge/github.com/holdemlab/sshdeck-core.svg)](https://pkg.go.dev/github.com/holdemlab/sshdeck-core)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

The UI-independent core of [sshdeck](https://github.com/holdemlab/sshdeck), a
Go library for building SSH clients: sessions through jump hosts, tunnels,
keys, the session tree and settings, and local shells. It does not run the
system `ssh` and does not read `~/.ssh/config`.

## Install

Go 1.26 or newer:

```sh
go get github.com/holdemlab/sshdeck-core
```

Works on Linux, macOS and Android. Windows is not supported.

## Example

Run one command on a server and print its output:

```go
m := session.NewManager(session.Options{})
defer m.Shutdown()

settings := config.DefaultSettings()
settings.KnownHosts = "/path/to/known_hosts"
settings.Identities = []string{"/path/to/id_ed25519"}

closed := make(chan string, 1)
_, err := m.Open(session.Spec{
	Kind:     session.KindShell,
	Command:  "uptime",
	Settings: settings,
	Hops: []sshclient.Hop{
		{Name: "bastion", Host: "bastion.example.com", Port: 22, User: "ops"},
		{Name: "web", Host: "10.0.0.5", Port: 22, User: "deploy"},
	},
}, session.ObserverFunc(func(e session.Event) {
	switch e.Kind {
	case session.EventOutput:
		_, _ = os.Stdout.Write(e.Data)
	case session.EventPrompt:
		// A password, a passphrase or an unknown host key: ask the user,
		// then call m.Answer. This example gives up instead.
		log.Printf("giving up on: %q", e.Prompt.Text)
		_ = m.CancelPrompt(e.Session, e.Prompt.ID)
	case session.EventState:
		if e.Info.State == session.StateClosed {
			closed <- e.Info.Reason
		}
	}
}))
if err != nil {
	log.Fatal(err)
}
if reason := <-closed; reason != "" {
	log.Print(reason)
}
```

A host key that is not in `KnownHosts` yet is a prompt with `Echo` set: show
its text to the user and never answer it without asking.

## Packages

| Package | What it does |
|---|---|
| `session` | Runs any number of sessions independently of a window: attach, detach, replay, prompts, forwards, commands. |
| `config` | The session tree, settings and UI state files. |
| `sshclient` | Dialing through jump hosts, authentication, host keys, key install. |
| `tunnel` | Local, remote and SOCKS forwards. |
| `localshell` | A shell in a pty on this computer (not on Android). |
| `i18n` | Messages in English and Ukrainian. The front end calls `i18n.Set`. |
| `sshtest` | In-process SSH server. For tests only. |

## Paths

The front end chooses every file. `config` loads and saves take a path;
`config.LoadSettingsFrom` takes the front end's defaults, so set
`KnownHosts` and `Identities` there (the built-in defaults point into
`~/.config/sshdeck` and `~/.ssh`). Suggest a new key with
`sshclient.NewKeyPathIn(dir)`. `session` requires `Settings.KnownHosts` and
derives no path of its own.

## Using `session`

`Observer.Event` calls of one session are sequential. A slow observer slows
the remote down instead of losing output. Detach when the window is hidden or
destroyed and attach on return: the new observer gets the state, the last
`ReplayBytes` bytes of output and the pending prompt. Server-controlled text
(prompts, messages) must be rendered as plain text.

`Run` runs a command over the connection of a session and collects its output.
`OpenBeside` runs one in a terminal of its own beside a session, an editor for
example, as a new session that closes when the command or its parent ends.

What a front end must allow for:

- `Write` blocks while the far end does not take input. A large `Write` from
  inside `Observer.Event` can block until `Close`: send large input from
  another goroutine.
- After `Attach`, the new observer gets nothing until the previous observer's
  current callback has returned. Hand events over without blocking.
- `Options.OnLive` runs with internal locks held. It must only post work
  elsewhere and return.
- On a network that has gone silent, `Close` still returns within seconds, but
  the old connection (with a jump host, its goroutines too) may linger until
  the operating system gives it up.

## Android

- Pass absolute paths: `~` resolves to `/sdcard`.
- Set `UseAgent` to false; there is no ssh-agent.
- There is no local shell (`localshell.Supported()` is false).
- Detach when the activity pauses and attach when it resumes. `Options.OnLive`
  tells the app when it must keep the process alive.

## Tests

```sh
make check                    # everything CI checks
bash scripts/test.sh          # all|static|test|cross|consumer; VERBOSE=1 streams
```

`sshtest` runs a real SSH server inside the test, so no network or external
`sshd` is needed.

## Stability

Versions follow [Semantic Versioning](https://semver.org/). A
breaking change releases a new major version, also from 0.x, and is described
in the [release notes](https://github.com/holdemlab/sshdeck-core/releases).

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md). Report security problems privately, as
described in [SECURITY.md](SECURITY.md). Several files are kept identical to
sshdeck; CONTRIBUTING says which.

## License

[MIT](LICENSE)
