# Agent protocol

The agent makes outbound HTTPS calls only. Nothing connects in to a server.

| Call | Purpose |
| --- | --- |
| `POST /v1/enroll` | One-time token, host facts, public keys. Returns the agent ID |
| `GET /v1/commands?wait=25` | Next commands, by ID, so retries are safe |
| `POST /v1/events` | Batched events, numbered in order, resent until acknowledged |
| `POST /v1/report` | Heartbeat every 30 s, full health report every 5 min |
| `POST /v1/rotate` | Replaces the agent's key, signed by the old key |
| `POST /v1/support` | A support bundle the customer agreed to send |

Every call after enroll is signed with the agent's Ed25519 key:

```
X-Gantry-Agent:     <agent id>
X-Gantry-Timestamp: <unix seconds>
X-Gantry-Signature: base64(ed25519(METHOD \n PATH?QUERY \n TIMESTAMP \n hex(sha256(BODY))))
```

The gateway should refuse a timestamp more than 5 minutes off.

- [actions.json](actions.json): the closed list of commands and their parameters.
- [event.schema.json](event.schema.json): one event, the same as `gantry --json` prints.
- [manifest.schema.json](manifest.schema.json): a release manifest.
- [report.schema.json](report.schema.json): the health report, which is exactly what F07 lists.

A command is `{"id": "...", "action": "...", "params": {...}}`. Its outcome comes back as an event of
kind `command.result` with `data.command_id`, `data.ok` and `data.result`.
