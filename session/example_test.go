package session_test

import (
	"log"
	"os"

	"github.com/holdemlab/sshdeck-core/config"
	"github.com/holdemlab/sshdeck-core/session"
	"github.com/holdemlab/sshdeck-core/sshclient"
)

// Run one command on a server behind a jump host. The README shows the same
// code.
func Example() {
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
}
