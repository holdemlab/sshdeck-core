<!-- The title becomes the commit message and decides the release:
     feat: … (minor) · fix: … (patch) · docs:/test:/chore:/ci: … (no release).
     See CONTRIBUTING.md. -->

## What and why

<!-- What does this change, and what problem does it solve? Link the issue if there is one. -->

## Checklist

- [ ] `make check` passes
- [ ] Tests cover the change (`sshtest` helps for connection code)
- [ ] New exported names have doc comments; the README is still true
- [ ] No file listed in `testdata/provenance/verbatim.sha256` is changed
- [ ] The title follows Conventional Commits, with `!` for a breaking change
