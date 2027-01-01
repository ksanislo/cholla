---
title: Installing and Upgrading as a Service
description: Install Cholla as a systemd service, and upgrade it or change its settings with a test before and a way back after.
keywords: cholla upgrade, systemd service, deploy.sh, staging, revert, rollback, take over
---

# Installing and upgrading as a service

On Linux with systemd, `deploy.sh` installs a release and keeps it up to date. It is for a gateway that others depend on: a change is tried beside the live one first, connections wait during the change instead of being refused, and if the new one does not work, the one before comes back by itself.

```bash
curl -fsSL https://github.com/ksanislo/cholla/releases/latest/download/deploy.sh | sudo bash -s -- install
```

That starts with the default settings, which look for hosts on this machine and ask nobody for a key. To begin with your own instead, set it up before it goes live:

```bash
curl -fsSL https://github.com/ksanislo/cholla/releases/latest/download/deploy.sh | sudo bash -s -- stage
nano /opt/cholla-staging/settings/cholla.yaml
sudo /opt/cholla-staging/deploy.sh test --nothing-live
sudo /opt/cholla-staging/deploy.sh activate
```

### A beta or a release candidate {#beta}

"Latest" on GitHub is always the newest full release, never a beta or a candidate. So name the version, in the address and after `stage`:

```bash
curl -fsSL https://github.com/ksanislo/cholla/releases/download/cholla-v0.17.0-beta.2/deploy.sh | sudo bash -s -- stage 0.17.0-beta.2
```

`stage --pre` takes the newest of all releases, betas and candidates instead. Releases before 0.17.0 have no `deploy.sh` and cannot be staged. [Versions](../about/versions.md) has what a beta and a candidate are.

## Three folders

Each holds a complete release: the program, its settings and its keys. There are no others.

| Folder | Holds |
|---|---|
| `/opt/cholla-staging` | The next one, while it is being set up and tested |
| `/opt/cholla` | The live one. Nothing edits it |
| `/opt/cholla-old` | The one before |

`--dir` chooses another place the first time. The history of requests is in `/var/lib/cholla`, and what was done and when is in `/var/log/cholla-deploy.log`.

## Every change goes the same way

```bash
sudo /opt/cholla/deploy.sh status             # what is where, and whether it runs. Look before each step
sudo /opt/cholla/deploy.sh stage              # the latest release, with the live settings
                                              # or: stage 0.17.0, stage --pre, stage --settings
nano /opt/cholla-staging/settings/cholla.yaml # if something is to change
sudo /opt/cholla/deploy.sh test
sudo /opt/cholla/deploy.sh activate
sudo /opt/cholla/deploy.sh revert             # back, if you do not like it
```

`stage --settings` changes only the settings and keeps the program. Only releases, candidates and betas from GitHub can be staged. Paths in the settings are relative to the folder, such as `keys/agents.key`.

`activate` needs a test that passed within the last 4 hours and since the last start of the machine. It does not go ahead while a linked gateway is down or is being changed itself. After the change the new one has to become healthy and to pass on an answer. If only the hosts are busy, it gets up to a minute and then stays all the same.

New requests wait during a change, and none is refused. Answers that are under way get up to 5 seconds to finish. What takes longer is cut off, and the client has to ask again.

After a power cut in the middle of a change, the release that worked before runs again. `status` shows what is where.

!!! warning "Never replace files of the live release by hand"
    The gateway goes on with the program that it has, and the next start takes the file that is there, which may not run. `status` and every other call say so, and none of them restarts a gateway that answers because of it. The next `activate` or `revert` puts the program that runs back into its folder first, so that the way back works.

## What the test compares

The staged one runs on another port, with the same hosts. It cannot touch the history or the files of the live one. `test` compares the two and fails if a host, a client, a model, a name, a rank, a number of places or a context is missing or different, if somebody could see what they cannot see now, or if a kind of request is not answered. At the end it lists what it has compared and what it has not.

A difference that you want goes into `settings/trial.yaml`, as a part of the text that `test` prints:

```yaml
accept:
  - "the host old-box is gone"
requests:                      # more requests to try
  - {client: agents, model: large-chat, endpoint: big-box}
```

Coming from 0.17.0-beta.1 or an earlier version, one difference is meant. A client without a `max_rank` may now claim rank 5 at most: give `max_rank: 9` to those whose requests are urgent, and accept `the rank of NAME: a 9 counts as 5` for the others. What becomes of unknown names is then not compared, since these versions do not tell.

It finds the live one by itself, or you give `--live URL`. The log is compared with that of the service behind that address. If there is none to compare with, say `--nothing-live`.

!!! warning "A model has to be loaded"
    The test never makes a host load or switch a model, not even the [default model](../configuration/reference.md#default-model) that a host would go back to. So at least one host has to report a model that is loaded. A Saguaro and a linked gateway do so by themselves, llama-swap and llama.cpp with [`loaded_models_url` or `slots_url`](../configuration/reference.md). Otherwise no real answer can be checked, `test` and `activate` refuse, and you have to load a model first. Where no host ever reports what it has loaded, this tool can install Cholla, but not upgrade it.

    Switch no model yourself while the test runs. It goes by what the hosts reported last, up to 2 seconds ago. If a host is switched just before a request for its former model, the request makes it switch back.

## The port

Cholla's usual port, 40114, lies in the range from which Linux takes ports for outgoing connections. If any program happens to get it, Cholla cannot start until that connection ends: it keeps trying every 2 seconds, and a change that `deploy.sh` makes waits for 30 seconds before it gives up. An upgrade hands the open port over, so this concerns the first start, a take-over and a boot. `stage`, `test` and `status` warn about it and show the line for `/etc/sysctl.d/90-cholla.conf` that keeps the port free.

## Taking over an installation from before {#take-over}

`stage` does not know the settings of a service that was set up by hand, and puts the default ones into the staging folder. Copy yours there before the test. Here the old one is in `/srv/gateway`, its service is called `cholla`, and it listens on port 40114:

```bash
sudo cp /srv/gateway/config.yaml /opt/cholla-staging/settings/cholla.yaml
sudo cp /srv/gateway/ranking.yaml /opt/cholla-staging/settings/   # if there is one
sudo cp /srv/gateway/keys/* /opt/cholla-staging/keys/
sudo nano /opt/cholla-staging/settings/cholla.yaml                # the paths, see below
sudo /opt/cholla-staging/deploy.sh status
sudo /opt/cholla-staging/deploy.sh test --live http://127.0.0.1:40114
sudo /opt/cholla-staging/deploy.sh activate --take-over cholla
```

- Paths of keys become `keys/NAME`, as seen from the release's folder. Whole paths into the old folder would fail or keep you tied to it. The ranking file is looked for beside `cholla.yaml`, so its name is enough.
- Settings in the old service file, such as `Environment=OLLA_SERVER_PORT=...`, are not taken along. Put them into `cholla.yaml`.
- The copies become readable for the service only, whoever owned the files before.

!!! warning "If something listens on the port already, give `--take-over`"
    With the name of its service. Without it `activate` refuses and names the program. One that is not a service cannot be taken over: end it after the test, right before `activate`.

`activate --take-over cholla other-service` replaces services that were not made by this tool. Their service files and the folder that was there go to `/opt/cholla-old`, and `revert` brings them back. The services from before hand no port over, so connections are refused for a second or two, both ways. An old service that is still busy after 10 seconds is killed. That does not count as a failure, so that what its `OnFailure=` names is not started.

That folder may hold keys, backups or a history that exist nowhere else. So the next activation does not delete it before you have looked at it: `release-old` shows what is in it, with sizes, and gives a code. `release-old CODE` allows exactly that to be deleted. The same holds for anything else in the three folders that the tool has not put there.
