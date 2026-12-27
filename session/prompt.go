package session

import "github.com/holdemlab/sshdeck-core/sshclient"

// pending is the prompt waiting for Answer.
type pending struct {
	Prompt
	reply chan string
}

// Info implements sshclient.Prompter.
func (a *attempt) Info(msg string) {
	s := a.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if a.ctx.Err() == nil {
		s.push(Event{Kind: EventInfo, Text: msg})
	}
}

// Ask implements sshclient.Prompter: it emits the prompt and waits for
// Answer or for the attempt to be canceled.
func (a *attempt) Ask(prompt string, echo bool) (string, error) {
	a.askMu.Lock()
	defer a.askMu.Unlock()

	s := a.s
	s.mu.Lock()
	if a.ctx.Err() != nil {
		s.mu.Unlock()
		return "", sshclient.ErrCanceled
	}
	p := &pending{Prompt: Prompt{ID: s.m.prompts.Add(1), Text: prompt, Echo: echo}, reply: make(chan string, 1)}
	s.prompt = p
	s.push(Event{Kind: EventPrompt, Prompt: p.Prompt})
	s.mu.Unlock()

	select {
	case text := <-p.reply:
		return text, nil
	case <-a.ctx.Done():
		s.mu.Lock()
		if s.prompt == p {
			s.prompt = nil
		}
		s.mu.Unlock()
		return "", sshclient.ErrCanceled
	}
}
