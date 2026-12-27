# Security policy

sshdeck-core handles SSH credentials and decides which servers to trust, so
security reports are taken seriously.

## Reporting a vulnerability

Please **do not open a public issue**. Report it privately through GitHub:
[Security → Report a vulnerability](https://github.com/holdemlab/sshdeck-core/security/advisories/new).

Include what you found, how to reproduce it, the module version and the impact
as you see it. You will get an answer within a week. Once a fix is released,
the advisory is published with credit to you, unless you prefer otherwise.

## Supported versions

Fixes go into the latest release. Before 1.0 there are no backports to older
versions.

## Scope

Especially interesting:

- host key verification: accepting a changed or unknown key without a prompt,
  or writing to `known_hosts` without confirmation;
- credentials: passwords or passphrases reaching the disk, logs or another
  process; keys used for a host they were not meant for;
- jump hosts and tunnels: connecting through or exposing something other than
  what the caller asked for;
- output, prompts or messages from a server that affect the calling program
  beyond the data it is handed.

By design, and not a vulnerability: with `RememberPasswords` on, accepted
passwords stay in memory in the `Secrets` value the caller passes, and text
from a server is handed over unfiltered, so a front end must render it as plain
text or in a terminal emulator.
