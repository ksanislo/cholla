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

Put an HTTPS proxy in front of each Olla that exposes `/olla/` and nothing else, does not buffer responses, and keeps the `Via` header.

Check that they see each other:

```bash
curl -s https://llm.south.example/olla/fleet
curl -s http://127.0.0.1:40114/internal/status/endpoints
```

See [Peers](https://thushan.github.io/olla/concepts/peers/) for how it works and its limits.
