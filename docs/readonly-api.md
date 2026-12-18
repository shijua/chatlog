# Remote read-only API

Keep the chatlog backend on `127.0.0.1:5030`; expose only the gateway on the Mac's Tailscale IPv4 address:

```sh
GOTOOLCHAIN=go1.24.0 go build -o bin/chatlog-readonly ./cmd/chatlog-readonly
./bin/chatlog-readonly --addr <Mac-Tailscale-IP>:5030 --allow-peer <VM-Tailscale-IP>
```

## Manage the Mac gateway

Keep the Mac address and the single authorized VM in `~/.chatlog/readonly-gateway.json`
with permissions `0600`. Replace both placeholders with the appropriate Tailscale IPv4 addresses.

```json
{"addr":"<Mac-Tailscale-IP>:5030","allow_peer":"<VM-Tailscale-IP>"}
```

From the repository root, use the script in place of the direct gateway command above.

```sh
python3 scripts/chatlog_readonly.py start
python3 scripts/chatlog_readonly.py status
python3 scripts/chatlog_readonly.py restart
python3 scripts/chatlog_readonly.py stop
```

The default action is `start`. The script manages only `bin/chatlog-readonly` and
tracks its PID in `~/.chatlog/readonly-gateway.pid`. Start and restart require the
local backend's session endpoint to respond. Status checks the local listener and
backend without testing connectivity from the VM. If another process owns the
address, the script leaves it alone. Stop the managed gateway before changing its
configuration.

## JSON endpoints

All endpoints use GET and return JSON. `format=json` is optional; other formats are rejected.

| Endpoint | Accepted query parameters |
| --- | --- |
| `/api/v1/session` | `keyword`, `limit`, `offset`, `format` |
| `/api/v1/contact` | `keyword`, `limit`, `offset`, `format` |
| `/api/v1/chatroom` | `keyword`, `limit`, `offset`, `format` |
| `/api/v1/folded` | `format` (complete minimised-group list; no pagination or filters) |
| `/api/v1/chatlog` | `talker`, `time`, `sender`, `keyword`, `limit`, `offset`, `format` |
| `/api/v1/timeline` | `start`, `end`, `limit`, `cursor`, `exclude_talker`, `exclude_sender`, `format` |

Use chatlog's `keyword` for message search. See [timeline parameters and pagination](timeline-api.md) for account-wide time ranges.

### Folded/minimised groups

`GET /api/v1/folded` returns the complete current list from the decrypted macOS WeChat 3.x
`Group/group_new.db` → `GroupContact`, independently of the session list:

```json
{
  "items": [
    {"userName": "example@chatroom", "nickName": "Example group", "remark": "",
     "folded": true, "type_flags": 268435458, "chatroom_status": 1}
  ],
  "total": 1,
  "generated_at": "2026-12-09T12:00:00Z",
  "source_updated_at": "2026-12-09T11:59:50Z"
}
```

The verified Mac 3.8.9 `WCContactData.isInGroupBox` rule requires contact bit 1
(`m_uiType & 2`), minimised bit 28 (`m_uiType & 0x10000000`), and disabled group
notifications (`m_uiChatRoomStatus != 0`); the username must end in `@chatroom`.
Names are labels; match `userName` against timeline `talker` on the VM.

`generated_at` is the response generation time. `source_updated_at` is the newest
modification time of the decrypted database/WAL/journal, **not** the time a user
changed a group's setting. This is a current-state snapshot, not historical state
at each message timestamp; freshness depends on the existing decryption service.
VM clients should retain snapshots when historical reconciliation is needed.

Queries use SQLite read-only mode and a read transaction. Missing/unreadable or
incompatible databases return 500, unsupported platforms/versions return 501,
and a source that changes during the query returns 500 for retry. Never replace
the previous VM list with an empty list after an error. A successful empty list
is `items: [], total: 0`. Responses are not cached.

This endpoint exposes state only: timeline, chatlog, session and full/incremental
exports are unchanged. Keep every message in the VM's incremental files; apply
reminder, summary, follow-up or mention policies separately on the VM.

## Media endpoints

These GET endpoints return file bytes directly and accept no query parameters. `<md5>` is one 32-character hexadecimal media hash; it must resolve in the local media index.

| Endpoint | Response | Size limit |
| --- | --- | --- |
| `/image/<md5>` or `/image/v3_…` (see below) | JPEG, PNG, GIF, WebP or BMP | 32 MiB |
| `/file/<md5>` | Download attachment (`application/octet-stream`) | 64 MiB |
| `/voice/<md5>` | Original SILK, AMR, MP3, WAV or Ogg audio | 32 MiB |
| `/video/<md5>` | MP4 or WebM | 128 MiB |

Image, audio and video content signatures are checked. Attachments use `Content-Disposition: attachment` and a sandbox CSP. No transcription, automatic audio conversion, CDN download or Range forwarding is performed.

### Mac WeChat 3.x message keys

For images, voice and video, prefer these routes when a message MD5 is empty or absent from the media index:

| Endpoint | Fields from a timeline item |
| --- | --- |
| `/image/v3_<tableHash>_<localId>_<timestamp>` | `type=3`; convert `time` to Unix **seconds** |
| `/voice/v3_<tableHash>_<localId>_<serverId>` | `type=34`; keep `serverId` as a decimal string to avoid JavaScript rounding |
| `/video/v3_<tableHash>_<localId>_<timestamp>` | `type=43`; convert `time` to Unix **seconds**, not milliseconds |

The gateway derives a fixed Image, Audio or Video path from the message fields. Table hashes must be hexadecimal; IDs must be canonical positive decimals (`localId` and image/video timestamps: uint32; voice server ID: uint64). The same media size and format limits apply.

Both image routes support thumbnail fallback for recognized Mac 3.x image paths: HD, original, thumbnail, then thumbnail preview, advancing only on 404. Successful responses include `X-Chatlog-Media-Variant: hd`, `original`, `thumbnail`, or `indexed` (an unclassified indexed path). `/image/<md5>` first resolves the media index; if no path is indexed, it returns 404 and the agent should use the message-key route.

Missing images return 404 after all candidates fail; missing audio/video originals also return 404. Video thumbnails are not substituted. These rules cover the verified Mac 3.x naming schemes, not all historical files. Invalid media or oversized responses return 502. These routes do not accept arbitrary file paths.

## Access restrictions

- Only GET from the configured `--allow-peer` IP is accepted; other sources receive 403. Forwarded IP headers are ignored.
- Unknown routes, encoded paths, request bodies, and duplicate or unknown query parameters are rejected. Client headers are not forwarded and backend redirects are not followed.
- Direct `/data/`, MCP, message sending and file writing are not exposed. Search, diary and Moments/SNS APIs are not implemented.
- Responses use `Cache-Control: no-store` and `X-Content-Type-Options: nosniff`.

The default gateway listener is `127.0.0.1:5031` for local checks. Only loopback and Tailscale IPv4 listeners are allowed. Configure tailnet access separately; the gateway does not change Tailscale policy or provide application authentication. The allowed VM can read all API-accessible messages and media. Keep the original backend private; these restrictions apply only to the gateway.
