# Routing and failover

[Back to the README](../README.md)

## Why this exists

Anthropic exposes materially different commercial models for access to the same Claude model families:

- Claude Max is a fixed monthly subscription with rolling usage limits.
- Claude API is metered by token.
- Together AI, OpenRouter and Amazon Bedrock all offer metered access to Claude-family or comparable models outside Anthropic's own billing.

Anthropic's Claude Code gateway documentation explicitly supports `ANTHROPIC_BASE_URL` with an existing claude.ai subscription login. Setting only the base URL keeps the subscription credential active and the subscription's usage limits and billing continue to apply. Claude Burst uses that supported gateway mechanism and respects the subscription limit rather than trying to evade it.

## Routing behaviour

1. Claude Code sends `/v1/messages` to `http://127.0.0.1:7777`.
2. Claude Burst forwards the request to `https://api.anthropic.com` unchanged, including the user's saved Claude subscription OAuth credential and required beta headers.
3. Successful responses stream straight back to Claude Code.
4. Generic `429` responses do **not** trigger overflow.
5. Overflow activates only on a `429` whose subscription headers indicate a rejected unified limit (a `400` or `529` sent while a window shows rejected, as on overage, is that error and never fails over), for example `anthropic-ratelimit-unified-status: rejected`, or when an explicit subscription-limit error is returned.
6. Claude Burst reads Anthropic's reset timestamp and persists it against **the model that was refused**, not the account.
7. The rejected request is replayed down that model's `fallback_chain` first, another Claude model, still on the subscription, still free.
8. Only when every rung has a rejection window of its own does the request go to the configured secondary, Together AI, OpenRouter, any other OpenAI-compatible endpoint, or Amazon Bedrock, using a credential stored in macOS Keychain.
9. Later requests for that model skip straight to the rung (or the secondary) until the reset time plus a small safety grace period; other models are untouched.
10. The first request after that time goes back to Anthropic Max automatically.

## When the network itself is the problem

A laptop changing WiFi looks like an Anthropic outage from the inside, and failing over does
not help: the secondary is behind the same network. These rules keep it from being treated as
one (the first three from the 2026-09-21 evening, when a hotspot-to-LAN switch put a healthy primary's
traffic behind a secondary that could not answer for five minutes):

- **A dead pooled connection is retried once, on a fresh one, with or without a secondary.** A
  `write: broken pipe` means the kept-alive connection died and the server never saw the
  request; a local address that vanished (`can't assign requested address`) is the same
  network switch seen from the other side. Read-side resets are *not* retried. With no
  secondary configured this one resend is all Burst does before handing the error to Claude
  Code, whose own retries show on screen.
- **A request that was sent and got no answer is never sent again.** `timeout awaiting response
  headers` means the whole request went out, so the model may be running it, and a second
  copy would run (and be billed) twice. It used to get one resend. Now the error counts
  towards failover as any other and goes back to Claude Code. A request that does not ask for
  a stream gets 10 minutes for its headers and not `response_header_timeout_seconds`: its
  headers only come once the whole reply has been generated.
- **A reply that breaks half way is not passed off as a whole one.** If the upstream's
  connection dies part way through a model reply, Burst closes Claude Code's connection without ending the
  response, as it would have closed without Burst, logs `error stage=upstream_stream` and
  records the request as a 502 with the tokens it used. A secondary's translated stream ends
  with an `error` event.
- **Anthropic gets about 30 seconds before anything fails over.** Errors that prove nothing was
  sent (a connect or TLS handshake timeout, a failed lookup) are retried at 2, 4, 8 and 16
  seconds; then the request goes down the model's `fallback_chain` on the subscription; only
  then to the secondary.
- **A request nobody is waiting for never fails over.** If Claude Code gave up while the retries
  ran, the request ends there: no window, no alert, nothing sent to a paid provider.
- **Silence while DNS is down does not fail over.** If the far side did not answer (a timeout,
  not a refused or reset connection) *and* the control lookup of `www.apple.com` fails, the
  request gets a fast, explicit 502 instead of waiting on a second dead host.
- **On a phone hotspot, a transport failure needs more evidence.** A phone's mobile data drops
  out for seconds at a time, which looks exactly like Anthropic being unreachable. While the Mac
  is on a hotspot, transport failures must repeat before they open an overflow window, rather
  than the single failure that is enough on a fixed network.
- **An outage window is short and releases itself.** A window armed by failures (as opposed to
  a rate limit) lasts `metered_failover.window_seconds` (60 s), not the 5-minute unknown-reset
  default, and ends the moment the secondary also fails at the transport level.

## Limits are per model, and are never inferred

Anthropic's claim headers name the *bucket* that was exhausted (`five_hour`,
`seven_day_opus`, `seven_day_overage_included`, …) but nothing in the response states which
**models** that bucket covers. Claude Burst does not guess: only the model that was actually
refused gets a window. If a limit really is account-wide, the next model discovers that for
itself on its first request, one rejection, which bills nothing.

Guessing the other way is what cost real money. Until 2026-09-20 any reported limit armed
one account-wide window, so a single refused Fable request sent **every** model to the paid
secondary for the next two days while Opus was answering normally.

`fallback_chain` in `config.json` is the ordered list of models to try on the subscription
before spending anything:

```json
"fallback_chain": {
  "claude-fable-5-1": ["claude-opus-5-5"],
  "claude-fable-5":   ["claude-opus-5-5"]
}
```

Those two are the shipped default. `claude-opus-5` → `claude-sonnet-5` works the same way
but is left for you to add deliberately, it is a much larger capability drop than a cost
saving justifies by default. A rung is skipped when it is inside a window of its own, and a
chain that names its own key is ignored rather than retrying the model that was just refused.

The dashboard's **Actions** section has a *Try another Claude model before the secondary*
toggle that turns the whole thing off live, without a config edit or a restart, and shows
which models are currently refused and where their traffic is actually going. `claude-burst
status` prints the same thing as `refused:` lines.

The forced window (`claude-burst force-secondary`, or **Force secondary** on the
dashboard) is still account-wide and deliberately bypasses the chain: its only purpose is to
exercise the secondary, and quietly serving a different Claude model instead would defeat
the only test that path ever gets.

Only `/v1/messages` participates in any of this. Everything else, `count_tokens`, and
Claude Code's control-plane traffic such as Remote Control's long-poll and settings fetch -
always goes to the primary, never fails over, and does not feed the failover detector in
either direction. There is nowhere correct to send those: an OpenAI-compatible endpoint has
no equivalent of a Remote Control long-poll, and translating a `count_tokens` body would
bill a full generation to answer "how many tokens is this". Just as importantly, a dropped
long-poll is not evidence that inference is failing and must not be able to open a paid
overflow window, and a healthy long-poll is not evidence that it has recovered.

Claude Burst does not rotate Max accounts, suppress quota signals, fabricate headers, or attempt to extend the Max allowance. The subscription limit remains authoritative.

## Claude Burst Swarm

Swarm spreads work across free and cheap providers. It is off unless `config.json` has a `swarm` block, and without one routing is exactly as described above.

### The hive

- **The Queen** is your main Claude session. It stays on your subscription, plans the work, hands out tasks and checks what comes back. Swarm never moves it: only the overflow above does, when the subscription runs out.
- **Hive Workers** are the helper agents the Queen sends out. Their requests go down their own chain of free or cheap providers.
- **Forager Routing** spreads conversations across the free providers available, like foragers working different flower patches. Each conversation keeps returning to the same provider.
- **Scout Dispatch** sends scouts out in two or three directions at once with the same request. The first one back with a good answer wins.

The idea comes from the free-swarm projects, where a main Claude session plans and checks while workers on free models do the grunt work. Claude Burst Swarm does the same inside the gateway, so it works with ordinary Claude Code and there is no separate tool to run.

### Hive Workers

A lane matches requests by the model they ask for. Tell Claude Code to run helper agents on a model your main session does not use, such as Haiku (in Claude Code, a subagent's `model` setting; check Claude Code's documentation for the current options), then match that model in a lane:

```json
"swarm": {
  "hive_workers": [
    {
      "name": "helpers",
      "match_models": ["claude-haiku-*"],
      "routes": ["groq-free", "openrouter-free", "secondary"],
      "mode": "in_order",
      "when_exhausted": "primary",
      "prune": true
    }
  ]
}
```

- `routes` names routes: `secondary`, or the `name` of a `fallback_routes` entry. The primary can never be a lane route, and neither can any route that sends your Anthropic login.
- `mode` is yours to choose; Swarm never picks one for you, and a lane without a mode is refused with the list of modes available. `in_order` tries the routes in the order listed, as overflow does. `forager_routing` spreads the lane's sessions across its routes, and `scout_dispatch` races each request across them (both below).
- A route that is resting is skipped. A route that answers out of credit or rate limited rests exactly as in overflow, and it rests everywhere it is used: resting is keyed by the route's name, not by its position.
- `when_exhausted` decides what happens when every lane route has failed or is resting: `primary` (the default) sends the request down the normal path above, `error` returns the last error to Claude Code.
- Overflow pruning applies to lane requests unless the lane sets `prune` to false.
- A lane pattern that matches a main-session model (Opus, Fable or a `fallback_chain` model) is warned about at startup, in `claude-burst status` and when the config is saved, because it would send your main session to free providers.

### Forager Routing

Forager Routing spreads traffic across several free providers at once, instead of using them up one after another. It is a mode for a Hive Workers lane (`"mode": "forager_routing"`) and for overflow (`"overflow_mode": "forager_routing"`). Without `overflow_mode`, overflow walks its routes in order, as before.

```json
"swarm": {
  "overflow_mode": "forager_routing",
  "forager_routing": {
    "routes": ["groq-free", "openrouter-free", "cerebras-free"],
    "pick": "round_robin",
    "sticky_minutes": 30
  }
}
```

- For overflow, the group is `forager_routing.routes`, or the secondary plus every fallback route when that is empty. Routes outside the group are still tried afterwards, in their usual order. A lane's group is its own `routes`.
- `pick` is yours to choose, and Forager Routing is refused without one: `round_robin` takes the next awake route in turn; `most_headroom` takes the awake route whose rate-limit headers (`x-ratelimit-remaining-requests`, else `x-ratelimit-remaining-tokens`) last showed the most left. A route that never sends them counts as the average of those that do, and with none, round robin decides.
- A session (Claude Code's session id) stays on the route it was given for `sticky_minutes` (default 30; -1 turns it off) while that route is awake, so a conversation does not switch models halfway through a task.
- If the picked route fails, the other awake routes in the group are tried, then the routes outside it, then the request fails as today. The primary, and any route that sends your Anthropic login, can never be in the group.

### Scout Dispatch

**Why it is off by default.** Burst never sends a request again once it was sent and got no answer, because a second copy would run, and be billed, twice. Scout Dispatch breaks that rule on purpose, for one reason only: speed. Each request goes out two or three times, so free allowances run out two or three times faster. So it is limited to free routes and small requests, and the waste is always recorded.

It is a mode for a Hive Workers lane (`"mode": "scout_dispatch"`) and for overflow (`"overflow_mode": "scout_dispatch"`).

```json
"swarm": {
  "scout_dispatch": {
    "max_parallel": 2,
    "max_input_tokens": 60000,
    "allow_paid": false
  }
}
```

- **Free routes only.** A route can be used by Scout Dispatch only if its route definition has `"free": true`; a paid route is refused unless `allow_paid` is true. For overflow, every overflow route must qualify. The primary, and any route that sends your Anthropic login, can never be used.
- The request goes to up to `max_parallel` awake routes (default 2, at most 3), in the group's order.
- **The winner** is the first route to produce real content: for a streamed reply, its first content block (not its headers, which can arrive quickly and still be followed by an error); for a reply that is not streamed, the first complete successful reply. The other scouts are cancelled at once, so their connections close and the providers stop generating.
- A scout that answers out of credit or rate limited is rested as usual.
- Requests larger than `max_input_tokens` (default 60,000, estimated at four bytes a token) are not scouted: they walk the group in order. Big contexts multiply the waste and break free-tier limits.
- If every scout fails, the group's remaining routes are tried in order, then `when_exhausted` (lanes) or today's behaviour (overflow).
- If Claude Code cancels, every scout is cancelled with it.
- Each losing scout writes a `metrics.jsonl` row noted `scout waste`, with at least the request's input counted as its tokens.

The order a model request is checked in: a Hive Workers lane first, then the normal path (the subscription, then `fallback_chain`, then overflow). `count_tokens` and Claude Code's control traffic never touch Swarm. Each request Swarm handles is recorded in `metrics.jsonl` with a `swarm` field naming the part (`hive_workers`, `forager_routing`, `scout_dispatch`).

## Overflow pruning

Every overflow request resends the whole conversation to a metered provider, and most of it is old tool output. Before it is sent, tool results older than the most recent 10 are replaced with a one-line note, and any single result over 40 KB keeps only its start and end. The subscription is never pruned: Anthropic caches its context, and rewriting it on every request would break the cache. The dashboard's **Context & cache** panel has the switches, what was not sent, the cache hit rate per route, and a verdict that turns red if pruned requests fail more often than unpruned ones. The settings are `secondary_pruning` in [Configuration](configuration.md).

## Forcing the secondary

A subscription primary only fails over on genuine exhaustion signals, which cannot be
provoked on demand, so the secondary path stays unexercised until the day it is needed,
which is the worst possible moment to find out it is misconfigured. To exercise it:

```bash
claude-burst force-secondary --minutes 15   # inference goes to the secondary
claude-burst reset                          # back to the primary immediately
```

The forced state is recorded with `limit_claim: "forced"`, so neither the metrics nor
`status` ever imply Anthropic reported a limit it did not.
