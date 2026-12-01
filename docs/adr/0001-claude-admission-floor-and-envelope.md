# Choose the Native Claude Code Path by a Version Floor and a Helper Envelope

Status: accepted
Date: 2026-11-11
Amended: 2026-11-13, 2026-12-01

The proxy sends native Claude Code requests on its Claude Code path. It used
to treat exactly one Claude Code version as native, plus helper requests whose
beta lists matched captured profiles, so every Claude Code release left that
path until the pin and the lists moved. Now a request is native when
upstream's four Claude Code signals hold and its claude-cli version is at or
above claude-header-defaults.user-agent, compared as full semver. The floor
has no upper bound: claude-cli/999.0.0 is native too. Helper requests may
instead pass a structural envelope: the session header equals the session in
metadata.user_id, a JavaScript/Node transport with every header the send path
would otherwise fill, a non-empty beta header, and a Claude Code identity
sentence in system block 0. With claude-code.forward-unconfirmed-as-sent
true, every other Claude-format request goes upstream as sent: only the
credential changes, and nothing is dressed as Claude Code. With it false,
upstream's path runs for those requests, as at fa11a573. No check proves
which program sent a request; a client that copies the whole envelope takes
the native path, as one that copies the four main signals does.

Rejected: exact-version pin with per-upgrade allowed lists -- every release left the native path until a gate run moved the pin and re-measured the helper profiles.
Rejected: upstream's same-major-minor floor -- it sends 2.2.0 and 3.0.0 off the native path, which re-creates the per-upgrade pin at each minor release.
Rejected: identity after a billing block on the envelope -- newly native billing-bearing helpers would get cch inserted or re-signed; they keep upstream's measured routes.
Rejected: a TLS ClientHello upgrade test -- the proxy sends its own compiled hello, and no consumer of a capture exists.
Rejected: a local refusal of unconfirmed clients -- it refused the security-guidance plugin's review and T3 Code's WebFetch helper.
Rejected: an as-sent path with no switch -- the owner keeps upstream's path as the default.
Rejected: forwarding confirmed Claude Code as sent, with only the credential and the OAuth beta -- the owner keeps the per-login identity (2026-11-30).
