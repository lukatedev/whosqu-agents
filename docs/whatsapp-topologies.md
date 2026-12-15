# WhatsApp topologies in v0.0.2

The v0.0.2 design supports three WhatsApp topologies per tenant: wabridge
only, cloudapi only, and hybrid. The channels and their accounts must be
configured for the tenant before selecting a topology.

## Wabridge only

Wabridge connects through whatsmeow as a WhatsApp linked device. Use a
dedicated number for this channel and pair the bridge with the phone using
the QR flow below. This uses an unofficial API; the operator must accept the
associated risk before using it.

## Cloud API only

Cloudapi connects through Meta's WhatsApp Cloud API. It can optionally use
WhatsApp Business App Coexistence, allowing the Cloud API and the business app
to share a number. Human activity on the business phone can then be surfaced
as an echo for handoff.

## Hybrid

Hybrid assigns agent replies and human takeover messages to different channel
accounts. The agent sends through `agent_outbound_channel`; messages sent by a
human during takeover use `human_takeover_channel`. The accounts can use two
numbers, or share a number with Coexistence, subject to the caveats below.

Configure the topology in the tenant runtime config:

```yaml
whatsapp:
  topology: hybrid            # wabridge | cloudapi | hybrid (absent = legacy: every channel independent)
  agent_outbound_channel: cloudapi:main
  human_takeover_channel: wa-bridge:main
  echo_handoff: true          # a message typed by a human on the business phone pauses the agent for that chat
  read_handoff: true          # wabridge only: a chat read on the business phone is left to the person who read it
```

Channel references use the channel type and account name, separated by `:`. The bridge channel type is `wa-bridge` (for example `wa-bridge:main`), not `wabridge`.
When `topology` is absent, legacy behavior applies: every channel is
independent.

## Echoes and handoff

Cloudapi receives messages sent from the business app in the webhook field
`smb_message_echoes`. Wabridge emits `echo` events for `IsFromMe` messages
sent from another linked device.

With `echo_handoff` enabled, a human's echo pauses the agent for that chat and
opens a handoff. The engine never answers an echo. Messages sent by the engine
itself are never treated as echoes, preventing its own replies from triggering
a handoff. An echo counts as the engine's own when its platform id is in the
outbox, or when the outbox holds a message (pending, in flight or sent) to the same
normalized chat on any WhatsApp channel within the last 2 minutes with the same
text (or the same attachment kinds and sizes). This covers hybrid and Coexistence
on one number, where the companion sees an engine send under a different id.
An echo from a chat without a conversation opens one.

## Reads and handoff

On wabridge, the linked device also receives the read receipts of the business
account. With `read_handoff` enabled (the default), a direct chat that someone
reads on the business phone is left to that person:

- Read before the agent answers: the message is recorded and the model is not called.
- Read while the agent is writing: the reply is dropped. Tools that already ran are not undone.
- Read after the agent answered: the next message waits up to one minute. If
  it is read in that minute, it stays with the person. If it is not, the agent
  answers it and has the chat back.

An echo on wabridge counts as a read, so a handoff opened by an echo also ends
when a later message stays unread for one minute. With `read_handoff: false` it
lasts until someone releases it. Handoffs from an escalation, a keyword or the
panel always last until released, and replying or assigning from the panel turns
an echo handoff into one of those.

A message that was read and never followed by another gets no answer from the
agent. Reads of groups, of messages older than 24 hours and of messages the
engine does not know are ignored. The Cloud API does not report reads made on
the phone, so cloudapi and hybrid topologies keep only the echo rule. If the
phone has read receipts turned off, WhatsApp still tells the linked devices
(`read-self`).

The bridge shows "typing" while the agent writes. The device appears online for
up to 15 seconds after it, because WhatsApp only shows typing from an online device.

In hybrid mode, send a human takeover message with:

```text
POST /v1/agents/{agent}/handoffs/{conversation}/messages
```

The message is sent through `human_takeover_channel` and publishes a
`handoff.message` event. The SSE stream carrying events arrives in phase 1C.

## Deduplication

The engine deduplicates inbound messages by `(tenant, normalized_chat_id,
external_message_id)`. A secondary five-second content-hash window catches
the same customer message observed on two channels, so it is processed once.

## Coexistence caveats

Whatsmeow issues [#916](https://github.com/tulir/whatsmeow/issues/916) and
[#1302](https://github.com/tulir/whatsmeow/issues/1302) describe risks around
stale `@hosted.lid` sessions and companion unlinking. The bridge uses a
circuit breaker to limit retries and emits a `channel.degraded` event when the
channel is degraded (the owner is asked to check the phone). While the breaker is
open the bridge acknowledges and drops messages it cannot decrypt; those messages
are lost. The bridge reports `connected`/`recovered` when it is healthy again. Event streaming arrives in phase 1C.

Two numbers, one per channel, are the most robust setup. Coexistence on one
number is supported but prone to degradation; monitor the bridge and be
prepared to pair it again if the companion is unlinked.

## QR pairing

A `studio-unscoped` role can start wabridge pairing with:

```text
POST /v1/agents/{agent}/channels/wa-bridge/{account}/pair
```

The response contains `{state, qr, expires_at}`, where `state` is `pending`, `paired`, `failed` or `expired`. Up to 8 pairing sessions run concurrently; each lives 3 minutes. Scan the QR code from the
WhatsApp phone, then poll the same path with `GET` for pairing state. The QR
expires at `expires_at`; start pairing again if it expires before pairing is
completed.
