# Models, Thinking And Native Mode

Choose Model, Thinking and Mode from the current Proxy catalog. The available
Gemini and Claude family/Thinking pairs come from the bound CLI's advertised
IDs; unsupported pairs fail before prompting. On a model switch, Thinking
defaults to Medium when advertised, otherwise the first supported level,
rather than reusing the previous model's value. Live ACP sets the exact model
and its native Thinking option. Fixed or unknown variants do not gain
invented levels. The legacy standalone Runtime only offers Gemini.

Mode is agy's own: `default` (ask before edits and commands),
`accept-edits` (approve file edits in the workspace), `auto` (approve edits
and safe commands, ask before irreversible actions) and `plan` (plan before
executing). Before a session exists the control lists these agy 1.5.20
modes, then the modes the latest live session reported. The default is
conservative `default`. Explicit choices are validated against the live
advertisement; Gian does not substitute `ask` or silently choose a more
permissive mode. Agent defaults apply to new sessions, and an explicit
new-session choice takes precedence. Per-turn values follow the current
native catalog.

Legacy defaults containing a full native variant ID remain accepted when a
separate Thinking value is omitted. Conflicting explicit selections are
rejected, not coerced. Older Agent controls may still show the legacy combined
choice; canonical split-display migration is not claimed by this release.

Native approval buttons return the exact option ID advertised for that
request. Rejecting is not an allow operation. An approval card stays open
until it is answered, the turn is interrupted or the session closes; it does
not expire.

A message sent while agy works steers the running turn: agy takes it at once
and continues its work with it, and the turn ends once. While an approval
card waits for its answer agy cannot take a message; answer the card first,
and the queued message is sent then. A disconnected, cancelled or
uncertain turn is never blindly replayed; inspect its state before continuing.
Closing the local session asks agy to close it, which stops that session's
background work, and then detaches it. It does not delete native history.

Workspace roots, including Gian's attachment directory, describe context;
they do not grant filesystem permissions or change native Mode. Messages can
carry files, and images when the Runtime accepts images (up to 20 MB each);
the same applies when you steer a running turn. Edits agy completes appear as
changes with their diff. Context occupancy is reported when available; monetary
usage or billing-token totals are not synthesized.
