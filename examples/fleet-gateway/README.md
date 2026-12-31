# Fleet Gateway Example

One Olla in front of several [llama-swap](https://github.com/mostlygeek/llama-swap) hosts, so chats keep working while any one machine is stopped.

```
clients  -->  Olla :40114  -->  big-server    (up to 8 at once)
                           -->  workstation   (up to 2)
                           -->  remote-site   (up to 2)
```

- **Fill in order:** requests go to the highest-priority host until it reaches `max_active`, then spill to the next. When every host is full, traffic returns to the top host. Nothing is rejected or queued by Olla.
- **Chats stay put:** each conversation keeps its host, recognised by its history. Clients need no changes. It moves only if the host goes away.
- **Few model swaps:** Olla reads each host's `/running` and prefers hosts that already have the model loaded.
- **Background work stays out of the way:** when every host is full, requests marked low priority go to the last host that can take them without evicting a model, instead of the top one. Mark them with `X-Saguaro-Priority: low` or `"priority": "low"` in the body.
- **Hosts can leave:** stop llama-swap on a machine and Olla routes around it within seconds; start it again and it rejoins within about a minute.

## Files

| File | Purpose |
|---|---|
| `olla.yaml` | Gateway configuration |
| `ranking.yaml` | Optional [model ranking and task names](../../docs/content/concepts/model-ranking.md), if `olla.yaml` names it |
| `olla.service` | systemd unit for Olla |
| `llama-swap-graceful-stop.conf` | systemd drop-in so stopping llama-swap lets active replies finish |

## Install

Build a binary (needs Go, and Bun for the dashboard), then install it with its profiles:

```bash
make build-release
sudo useradd --system --no-create-home --shell /usr/sbin/nologin olla
sudo install -D -m 755 bin/olla /opt/olla/olla
sudo mkdir -p /opt/olla/config /etc/olla
sudo cp -r config/profiles config/models.yaml /opt/olla/config/
sudo install -m 640 -g olla examples/fleet-gateway/olla.yaml /etc/olla/olla.yaml
sudo cp examples/fleet-gateway/olla.service /etc/systemd/system/
```

Edit `/etc/olla/olla.yaml`, then check it. Unknown keys are only reported as warnings, so read the output:

```bash
cd /opt/olla && sudo -u olla ./olla -c /etc/olla/olla.yaml --validate-config
sudo systemctl daemon-reload
sudo systemctl enable --now olla
```

On each llama-swap host, install the drop-in:

```bash
sudo install -D -m 644 llama-swap-graceful-stop.conf \
  /etc/systemd/system/llama-swap.service.d/graceful-stop.conf
sudo systemctl daemon-reload
```

## Check it

```bash
curl http://127.0.0.1:40114/internal/status/endpoints

curl -si http://127.0.0.1:40114/olla/proxy/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"model":"YOUR_MODEL","messages":[{"role":"user","content":"hello"}]}' | grep -i x-olla
```

`X-Olla-Endpoint` names the host that answered. From a chat's second turn onward, `X-Olla-Sticky-Session` should read `hit`.

## Things to know

- **No client authentication until you list `clients`.** Without them, anyone who can reach the port can use every backend with the credentials Olla holds, so bind to a private address and firewall it. With them, each user needs a key and reaches only the hosts in their keychain, or every host if they have none; see [Clients and Keychains](../../docs/content/configuration/clients.md) before putting Olla behind a public name. The dashboard at `/internal/ui/` is loopback-only by default, but without `clients` the other `/internal/` routes are not restricted.
- **Caps are soft and per Olla.** A burst can briefly exceed `max_active`, and two gateways sharing a host do not see each other's requests, so split the cap between them. To share hosts with another Olla, make it a [peer](../olla-peers/README.md) instead of listing its hosts.
- **llama-swap has its own limit.** Its `concurrencyLimit` (default 10 per model, including queued requests) answers 429 above it, and Olla passes that on. Keep it above `max_active` plus some overflow.
- **Replies over 30 seconds are still cut** when llama-swap stops. Check for active requests first if that matters.
- **To take a host out without stopping it**, give it `hold_files` and create one of the files: it gets no new requests until the file is gone. Keep them outside `/tmp`, or set `PrivateTmp=no` in `olla.service`; Olla warns at startup if it could not see them.
- **Saguaro hosts** use `type: "saguaro"`, directly or behind llama-swap: see [Saguaro](../../docs/content/integrations/backend/saguaro.md).
- **Restarting Olla forgets which host each chat was on.** Each open chat is routed afresh once.

The behaviour above is covered by [`test/scripts/fleet`](../../test/scripts/fleet/README.md).
