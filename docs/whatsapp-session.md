# WhatsApp session and security model

sltty links to WhatsApp **as a linked device** (the same mechanism as
WhatsApp Web and Desktop), with
[whatsmeow](https://github.com/tulir/whatsmeow). This is **not an official
WhatsApp client API**: WhatsApp's terms do not provide for third-party
clients, and an account can be restricted for using one. Use it at your own
risk, and not with an account you cannot afford to lose.

sltty is unaffiliated with WhatsApp or Meta. “WhatsApp” is a trademark of
WhatsApp LLC.

## Logging in

```text
sltty login whatsapp      # a QR code: scan it from your phone
sltty logout whatsapp     # forget this computer's session and cache
```

On the phone open WhatsApp → *Settings → Linked devices → Link a device* and
scan the code. WhatsApp sends the recent history once, while pairing; sltty
keeps it (see below), so link while you are ready to wait for it to arrive.

`sltty logout whatsapp` removes this computer's data only. To also revoke
the link, remove the device in *Linked devices* on the phone.

## What is stored, and where

Both files live in sltty's config directory (`sltty/` under your user config
dir), created readable by you only (`0700` directory, `0600` files):

| File | Holds |
| --- | --- |
| `whatsapp.db` | the linked-device keys. **As sensitive as a password**: whoever has it can read and send as you. |
| `whatsapp-cache.db` | the messages, conversation list and reactions sltty has seen, so a restart shows them again. Message text is stored in clear (it is not end-to-end encrypted at rest), protected only by the file permissions. |

Both are deleted by `sltty logout whatsapp`. Keep them out of backups and
synced folders; use full-disk encryption on the machine.

Attachments are not stored: sltty keeps the small preview WhatsApp sent and
the encrypted download reference, and fetches the original on demand.

## What works

- Conversations (chats and groups), sorted by latest message; WhatsApp's
  pinned and archived chats become the *Pinned* and *Archived* sections.
- History (as delivered at pairing, plus everything received while sltty is
  running), search (`in:` and `from:` work) and live messages.
- Send, reply (quoted), edit your own messages, react (the same emoji again
  removes it), and send files (pictures, video, audio, documents; up to
  64 MB). Received pictures open in the viewer.
- Edits, deletions and reactions from others, typing indicators, mute, pin
  and archive changes, and reading on the phone.
- Read receipts: opening a chat marks its messages read for the sender
  (unless you turned read receipts off in WhatsApp's privacy settings).

## What does not

- No threads (WhatsApp has none), no Activity view, no custom emoji.
- No presence: sltty never announces you as online, so your phone keeps
  notifying you.
- Voice and video messages show as a labelled line; they do not play.
- Status updates, broadcast lists and channels (newsletters) are ignored.
- History from before the link cannot be fetched later; what WhatsApp did not
  send at pairing is not available.
