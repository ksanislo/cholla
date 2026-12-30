# Two Ollas as Peers

Two sites, each with its own hosts and its own Olla, lending each other capacity.

```
north's clients  -->  north's Olla  -->  gpu-1, gpu-2
                           ^
                           |  HTTPS
                           v
south's clients  -->  south's Olla  -->  gpu-1
```

- `olla-north.yaml` and `olla-south.yaml` are the two sides. Each lists its own hosts and the other Olla.
- Each Olla tells the other which models it has loaded and where it has free slots, so a request goes wherever it can start soonest, and home when that is as good.
- A request crosses the link at most once. It never comes back.
- A chat stays on the host it started on, even behind the other Olla.

## Users and keys

Each site has two users here, `main` and `batch`, so four in all. Each Olla lists all four:

- **Its own users** have a key for each of its hosts and one for the other Olla.
- **The other site's users** have a key for each of its hosts, a lower `max_rank`, and no key for the other Olla, which is where they came from.

The key a user has for the other Olla is the `key` that Olla lists for the same user. Make one with `openssl rand -hex 32`. Keep key files readable only by Olla.

Put an HTTPS proxy in front of each Olla that exposes `/olla/` and nothing else, does not buffer responses, and keeps the `Via` header.

Check that they see each other:

```bash
curl -s -H "Authorization: Bearer $KEY_AT_SOUTH" https://llm.south.example/olla/fleet
curl -s -H "Authorization: Bearer $KEY_AT_NORTH" http://127.0.0.1:40114/internal/status/endpoints
```

See [Peers](https://thushan.github.io/olla/concepts/peers/) for how it works and its limits.
