# Fleet Gateway Tests

End-to-end checks for Olla in front of a small fleet of llama-swap hosts. Everything
runs locally against `ollamock --llama-swap`: no Docker, no GPUs, no real models.

```bash
go build -o build/olla .
python3 test/scripts/fleet/test-fleet.py build/olla
```

It needs Python 3 and, unless you pass `--mock`, Go to build the mock. Scenarios run in
parallel on free ports and take about a minute, most of it waiting for a stopped host
to rejoin. The exit code is non-zero if any check fails, and logs are kept in that case.

| Scenario | Checks |
|---|---|
| `capacity` | Hosts fill in priority order up to `max_active`; overflow uses `hot_overflow`, then returns to the top host; nothing is rejected |
| `shared_prompt` | New chats sharing a long system prompt spread out |
| `sticky` | OpenAI and Anthropic chats, with and without tool calls, stay on one host with no special headers, even above its cap |
| `failover` | An idle dead host is noticed within 5s; its chats move once and stay moved |
| `failing_host` | A host that answers a chat with a 5xx is left by that chat for a while and used by others again; three chats failed on one host are said once in the log, with what the answer said; a linked gateway is not left out as a whole for a failure of one of its hosts |
| `dial_timeout` | A host that silently drops connections is skipped. Reported as `SKIP` if the network answers for unroutable addresses |
| `swaps` | Interleaved chats on two models cause no swaps after the first loads |
| `burst` | A burst for an unloaded model loads it on one host |
| `or_better` | A name gets its model loaded; a better one that is in use answers at once, but not for ever; `or_better: false` waits for the name |
| `default_model` | A model group is answered by whichever member is loaded, on both API styles; its chats stay; an empty host loads the first member |
| `quality` | A minimum-quality request is answered by a loaded model of that tier or better, by name or header; below-floor answers carry `X-Olla-Degraded`; unknown tiers get a 400 |
| `ranking` | A task is answered by the nearest loaded model that is good enough, else the named level is loaded; an image skips a model that cannot see; chats keep their model; a changed ranking file takes effect, a bad one is reported and not used |
| `capacity_report` | Places come from what each host reports and follow the loaded model; a host too old to report is read by its slots; tasks with a context go only to hosts that have it, wait for a held one and get a 404 when there is none; a chat waits for shared context memory; a switching host gets nothing |
| `load_failed`, `engine_gone` | A Saguaro that could not load its model, or whose engine ended under a healthy server: nobody waits for it, its chats go on elsewhere, and it is used again once it works |
| `listed_models` | All lists of models hold what hosts report and nothing that only the ranking file names; a host that is off keeps its models, one that is removed does not |
| `machine_pages` | The page and API of an own Saguaro below the dashboard's address, without a setting: who gets them, other sites do not, a chat streams, a renamed host |
| `dashboard` | Behind a proxy, the viewer key opens the dashboard and its data, read only, and nothing else; missing and wrong keys open nothing; clients see no holds, ranking or links |
| `downgrade` | A better model makes room for lesser work once nothing has needed it for long enough, not while it runs a request; it comes back on demand and stays |
| `home` | Two backends on one machine, a peer and one hold for both: old model names mean a task and need no key from a trusted network, at the root path; forged headers do; unknown names and missing ones go to the task for the one client that asks for it, also through the peer, while other clients and embeddings get a 404; the task's fields are added, also at the peer, which applies its own host preference; a hold diverts at once, chats included; `/olla/places` counts the room for each client, and its `drained` waits for running requests and those of others |
| `overtake_waited` | One of rank 2 that has waited for long keeps a new 6 from going ahead on a full host, but no new 7 or 8 |
| `drain` | A stopping host finishes its active stream while new requests go elsewhere |
| `peers` | Two Ollas listing each other: a model loaded on the peer is used rather than swapped in at home, own hosts win ties, a full peer is left alone, forwarded requests never go back, reports cover only own hosts, and each shows the other's version |
| `start` | One host is well, one is down and comes up later, one takes connections without a word. The gateway serves the first at once, and answers 503 rather than 404 for a model that the others may have until they have been asked |
| `load_ahead` | With `load_empty_at_percent` an empty host loads the model once the loaded ones are half full, by a small request of Olla's own, and gets no chat before it is ready. Single requests leave it empty. `load_ahead_peer` does so at a peer's `join_at_percent`, `load_ahead_saguaro` with a host that refuses requests while it loads |
| `join` | Hosts with a lower priority share the load once the main one is half full, and a chat goes back to it once that has room again. `join_places` fills such a host up one place at a time: its second place waits for the main one to be full |
| `classes` | Three classes of hosts: the all-first one takes every new chat while it has a place, the normal ones begin once it is full, and the rear-loaded one joins at 50 % of those before it and takes the rest while they are full. A request never waits for a class |
| `peers_down` | A request the peer had no host for is retried at home; a peer without hosts goes down, and two such Ollas do not keep each other up |
| `peers_hosts` | Two gateways with Saguaros of the same names show each other's hosts, only those that the client may use, without addresses, clients or hold notes; places, a hold, a host that goes down and a dead gateway are seen. `peers_hosts_off` does so without `show_hosts`, and `peers_hosts_older` with an older version at one side, given with `--old-peer`, and is a `SKIP` without one |
| `peers_named_hosts` | A gateway asks another for one of its hosts, or for the first of several with a place: hosts outside its key, unknown ones, hosts of a third gateway and bad lists are refused with a mark, a full or held host is never replaced by another, a waiting request can be asked back, and the report tells at once of the host that has changed, and only of that one |
| `peers_sticky` | OpenAI and Anthropic chats stay on one host behind the peer |
| `peers_clients` | The same with client keys: every host sees the right user's key, caps hold across both, visitors are never sent back, and a limit or refused key at the peer sends work elsewhere |
| `defaults` | A config with only addresses and a ranking file: requests share out as designed, `/v1` works without a prefix, what the config switches off stays off, and the log says which. All other scenarios start with the queue, the fit of contexts, loading ahead and the way back to a lesser model off, unless they are about them |
| `go_back` | A host goes back to the default model by itself once nothing has needed its better one: not under a running answer, not after a call by name, not where nothing is loaded, and a failed load is not tried again at once |
| `go_back_needs` | What the default model cannot do on a host keeps the better one there: pictures, tools, the context of a task or of a name's ending, a long chat, each from a client and through a link, one request a second for three periods without a load |
| `go_back_others` | So does what others do with the host, seen in its list of requests or in `idle_s`, while general requests of our own do not |
| `go_back_unseen` | Others who take the host back at once, and of whom it says nothing, cost one try, which does not go on |
| `go_back_chat` | A chat whose picture or length the default model cannot take gets the better one at once; only other recent chats make it wait, which the statistics and the log say |
| `go_back_held` | A host that is held while it goes back does not keep the next one from it |
| `go_back_restart` | A trial beside the live instance never has a host go back; a stop during such a load is quick, and the next start uses what was loaded |
| `trial_default` | `--trial` with another default model than the live one's does not make that one load its own, and says what it left out |
| `go_back_taken` | Others who take the host back during its load cost a few loads, not one after the other |
| `named_later` | A model that is named while a better one is busy is loaded by itself once the host is free, and only once |
| `default_name` | Unknown and missing names are answered by `default_model` or the task `default` in all three APIs, changed while running; two places for it are an error; without one they get a 404 or 400 |
| `peers_names` | Both sides use the same names: a peer's tasks and aliases neither stop the ranking file from loading nor answer for a task, pattern or model here, at the start and after a change; other names and shared models still go through the peer; one warning for each name |
| `peers_other_name` | A peer has our model under another name: the log says what to write, and with that the peer helps when our host is full, for the name and for a task. `peers_other_name_old` does the same with an older peer, given with `--old-peer`, and is a `SKIP` without one |
| `peers_rank_hosts` | With a peer configured, a client's `max_rank` holds at hosts that read only the older rank headers or body fields, and an endpoint's own rank header is the only one it gets |
| `peers_wait` | Without a place at home a request waits in the peer's queue, by its rank. `peers_wait_limits`, `_large`, `_restart` and `_proxy` do so with the peer's request limits, a body it refuses, a restart of either side and a proxy between; in `_refused` its host turns the request down after the wait; `_gone` kills the peer while such a request is with it, and a host here takes it over, which the record says; `_older` has an older version at one side, given with `--old-peer`, and is a `SKIP` without one or if that version knows of the wait |
| `peers_wait_return` | A big host is held and comes back while a small peer is full: only a few wait at the peer, and the host's places go to those that wait, by rank and roughly by arrival, wherever they do. It prints the waiting times, and does the same with the `--old-peer` |
| `client_keys` | With `forward_client_key`, a host gets each client's own key (OpenAI and Anthropic) and none when the client sent none; other hosts get Olla's |
| `clients` | Each user needs a key and reaches only the hosts in their keychain, with the right credential at each, even on overflow and failover; lists and status show only their own; `max_rank` holds however a claim is written; only inference paths are open; a hidden model looks like none; errors name no addresses; request limits and pins are per user; no key is logged |
| `peers_all_hosts` | Clients with only a name and a key on both sides of a link: they use the linked gateway and a host added later, one with a list gets no more, and nothing that came through an Olla goes back or is told of the hosts on its own side |
| `live_keys` | The config file of a running Olla changes: a new key, by its hash from `--new-key`, works and the old one is refused, a running answer goes on and counts, a changed key file is enough, a half written or faulty file changes nothing and is reported, SIGHUP is quick, what needs a restart is named, and no secret is logged |
| `live_hosts` | The same for hosts, starting with none: added ones are used, a changed one keeps its state and chats, a removed one finishes its answer and gets nothing new |
| `holds` | A held host gets nothing new by any route, its running answer finishes, its chats move and stay moved; all held is a 503 with `Retry-After`; holds in a directory end at their `until`; status and log show the hold but not its token |
| `two_swaps` | When a host changed its model twice between two polls, its own report still counts, here and for linked gateways |
| `installed_models` | Hosts that list what they could load: a request for such a model waits for the load and gets its answer, one host loads it once, its closed port is no outage, the last host with a task's model is spared, as is a model that a chat has just used, pictures avoid a model that cannot see, and after a failed load another host takes over. An older host works as before |
| `saguaro` | Anthropic and OpenAI requests reach a Saguaro untranslated with the client's identity; a refused one goes elsewhere, translated if need be; loading pauses it without marking it offline; requests from elsewhere count as load; filtered names stay hidden |
| `saguaro_no_switch` | A host that answers 409 because it does not switch models for a request: another host gets it; without one the client gets the 409 at once, not a wait in the queue; the host stays healthy and is asked once. Its codes are used as well as the form of 1.4.4, and so for a host whose cards are reserved: no load is expected there, and the next request asks it again. The 403 for a key that may not load models counts like the 409, and is warned about once |
| `saguaro_idle` | An older Saguaro keeps its models while it is unloaded, and a request for one of them loads it again; they stay known while it loads and lists nothing; one that gets another model while held is not asked for the earlier ones |
| `saguaro_loaded_only` | With `only_when_loaded`, an unloaded host or one about to unload is never sent anything |
| `saguaro_clients` | The same with client keys, rank caps, token counting, a llama-swap in front, and what a client may see of a hold |
| `request_stats` | `/internal/stats/requests` has the state and times that a Saguaro reports, works with one that reports none, shows a client its own requests only, needs a key, and holds no text |
| `session_ids` | Chats are found by a client's session ID in a header or the body, or by their history |
| `chat_length` | With the fit of contexts on, a chat that the ratio alone would take past the limit of its host stays on the host that read it, turn after turn, because its length is what that host said of the last answer |
| `old_lists` | A model that a host no longer has after a start is asked of another host, with and without the queue, also when the host comes back later; nobody gets its 404 |
| `shared_state_folder` | A second gateway with the same `history_folder` reads the remembered models, says once that it saves none, and takes nothing away |
| `history` | The hourly summaries at `/internal/stats/history` are on without a setting, outlive a restart and a kill, half a line included, hold no text, address or unknown model name, are not for a client's key, and are never shared by two gateways; a read-only folder costs one warning and no request. `history_questions` asks for months many times over and leaves: other questions, the files and a stop are not held up. `history_full_disk` does the last with a full disk, where mount namespaces are allowed |
| `rank` | With rank routing on, low-rank requests skip overflow and, when all hosts are full, go to the lowest-priority one with the model loaded; others go to the top. Body and header, OpenAI and Anthropic; forwarded unchanged; pins win |
| `headers` | Priority headers and body fields reach the backend; endpoint headers override the client's |

Use `--only NAME` (repeatable) to run a subset and `--keep-logs` to keep logs on success.
