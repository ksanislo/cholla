// Pure view logic for the fleet cards: hosts, clients and the model ranking.
// Every name in here comes from a host or a file, so it is only ever rendered
// as text, and links are checked again although the backend has done so.
import type { ClientLoad, DashboardSettings, EndpointLoad, EndpointSummary, HostReport, InstalledModel, ModelRanking, PeerHost, QueueStats, RecentPerf, SiteLink } from './types';
import { fmtAgo, fmtBytes } from './format';
import { guarded, isObj, num, str } from './runtime';

const list = (v: unknown): Record<string, unknown>[] => (Array.isArray(v) ? v.filter(isObj) : []);

export const parseQueue = guarded((raw: unknown): QueueStats | null => {
  if (!isObj(raw) || typeof raw.enabled !== 'boolean') return null;
  return {
    enabled: raw.enabled,
    max_wait: str(raw.max_wait),
    waiting: num(raw.waiting),
    longest_wait_ms: num(raw.longest_wait_ms),
    since: str(raw.since),
    refused: num(raw.refused),
    given_up: num(raw.given_up),
    clients: list(raw.clients).map((c) => ({
      name: str(c.name),
      running: num(c.running),
      waiting: num(c.waiting),
      max_concurrent: num(c.max_concurrent),
      longest_wait_ms: num(c.longest_wait_ms),
      refused: num(c.refused),
      given_up: num(c.given_up),
      endpoints: Object.entries(isObj(c.endpoints) ? c.endpoints : {})
        .filter((e): e is [string, Record<string, unknown>] => isObj(e[1]))
        .map(([name, e]) => ({ name, running: num(e.running), max_concurrent: num(e.max_concurrent) }))
        .sort((a, b) => a.name.localeCompare(b.name)),
    })),
    endpoints: list(raw.endpoints).map((e) => ({
      name: str(e.name),
      running: Math.max(0, num(e.running)),
      others: Math.max(0, num(e.others)),
      max_active: num(e.max_active),
      reserved_slots: num(e.reserved_slots),
    })),
  };
});

export function isWebUrl(url: string): boolean {
  try {
    return ['http:', 'https:'].includes(new URL(url).protocol);
  } catch {
    return false;
  }
}

export const parseSettings = guarded((raw: unknown): DashboardSettings | null => {
  if (!isObj(raw)) return null;
  return {
    title: str(raw.title),
    links: list(raw.links)
      .map((l) => ({ name: str(l.name), url: str(l.url), endpoint: str(l.endpoint) }))
      .filter((l) => l.name !== '' && isWebUrl(l.url)),
  };
});

export interface HostCard {
  // A host behind a linked gateway says the same as an own one, but for holds and issues.
  endpoint: PeerHost & Partial<Pick<EndpointSummary, 'issues' | 'holds' | 'host_paused' | 'url' | 'join_at_percent' | 'load_class' | 'models_from' | 'hosts' | 'peer'>>;
  load: EndpointLoad | null;
  links: SiteLink[];
  // The linked gateway that the host is behind.
  via?: EndpointSummary;
  // That gateway's own load: what may be used there, over all of its hosts.
  viaLoad?: EndpointLoad | null;
}

/**
 * Whether a name is a linked gateway rather than an endpoint of our own. The endpoints list is
 * the only thing that says which is which, so a name on its own is never taken for a link.
 */
export const isLink = (name: string, endpoints: EndpointSummary[]): boolean => name !== '' && endpoints.some((e) => e.name === name && e.peer);

/** An endpoint's type. A linked gateway speaks like any other server, but is something else. */
export const typeText = (e: Pick<EndpointSummary, 'type' | 'peer'>): string => (e.peer ? 'peer' : e.type);

/** When an endpoint of a class gets new chats, for its card. Nothing for the normal one. */
export const classText = (e: Pick<EndpointSummary, 'load_class'>): string => {
  switch (e.load_class) {
    case 'all-first':
      return 'gets every new chat while it has a place';
    case 'front-loaded':
      return 'gets new chats before the normal ones, one place at a time';
    case 'rear-loaded':
      return 'gets new chats once the hosts before it are half full';
    case 'all-last':
      return 'gets a new chat only when every other host is full';
    default:
      return '';
  }
};

/** Whether a linked gateway's hosts say themselves which models they have loaded. */
export const hostsTellModels = (e: Pick<EndpointSummary, 'hosts'>): boolean => !!e.hosts?.some((h) => h.loaded_models);

/** What to call a host behind a linked gateway where there is only room for a name. */
export const nameVia = (host: Pick<PeerHost, 'name'>, via: EndpointSummary): string => `${host.name} (via peer ${via.name})`;

/** The marker on such a host's card, which also says when its gateway cannot be reached. */
export const viaText = (via: EndpointSummary): string => `via peer ${via.name}${via.status === 'healthy' ? '' : ` (${via.status})`}`;

/**
 * How many endpoints can answer, and how many there are: own ones and those behind linked
 * gateways. A gateway itself answers nothing, so it is never one of them, and while it is away
 * nothing is known about those behind it. One that is behind two gateways counts twice: nothing
 * in their reports says that it is the same.
 */
export function endpointsUp(endpoints: EndpointSummary[]): { up: number; total: number } {
  const behind = endpoints.filter((e) => e.peer && e.status === 'healthy').flatMap((e) => e.hosts ?? []);
  const all = [...endpoints.filter((e) => !e.peer), ...behind];
  return { up: all.filter((e) => e.status === 'healthy').length, total: all.length };
}

/** What of a host behind a linked gateway may be used from here, or "" without a limit. */
export function allowedText(via: EndpointSummary, load: EndpointLoad | null | undefined): string {
  if (!load || load.max_active <= 0) return '';
  const hosts = via.hosts?.length ?? 0;
  return [
    `you may use ${load.max_active}`,
    load.running > 0 && `${load.running} in use`,
    load.reserved_slots > 0 && `${load.reserved_slots} reserved for higher ranks`,
    hosts > 1 && `shared by ${hosts} endpoints`,
  ].filter(Boolean).join(', ');
}

export interface Party {
  name: string;
  via?: EndpointSummary;
}

/**
 * Who answers the requests that go to the endpoint of this name. Behind a linked gateway with
 * exactly one host it is that host. With several, only the gateway knows which.
 */
export function partyOf(name: string, endpoints: EndpointSummary[]): Party {
  const named = endpoints.filter((e) => e.name === name);
  const only = named.length === 1 && named[0].hosts?.length === 1 ? named[0].hosts[0] : undefined;
  return only ? { name: only.name, via: named[0] } : { name };
}

/** The same in one line. */
export const partyText = (p: Party): string => (p.via ? nameVia(p, p.via) : p.name);

function peerHostCard(host: PeerHost, via: EndpointSummary, viaLoad: EndpointLoad | null, links: SiteLink[]): HostCard {
  const p = host.places;
  return {
    endpoint: host,
    load: p ? { name: host.name, running: p.running ?? 0, others: p.others ?? 0, max_active: p.max_active ?? 0, reserved_slots: p.reserved_slots ?? 0 } : null,
    links: links.filter((l) => l.endpoint === `${via.name}/${host.name}`),
    via,
    viaLoad,
  };
}

/**
 * The links on an own host's card: those of the config, else the host's page as this gateway
 * passes it on.
 */
function ownLinks(endpoint: EndpointSummary, links: SiteLink[]): SiteLink[] {
  const set = links.filter((l) => l.endpoint !== '' && l.endpoint === endpoint.name);
  const page = str(endpoint.page);
  // Only ever below this address, so "//elsewhere/" is none.
  if (set.length > 0 || !/^\/[^/\\]+\/$/.test(page)) return set;
  return [{ name: endpoint.name, url: page, endpoint: endpoint.name }];
}

/** The hosts, unless nothing is known of them beyond what the herd table shows, and the linked gateways. */
export function hostCards(endpoints: EndpointSummary[], queue: QueueStats | null, links: SiteLink[]): HostCard[] {
  const cards = endpoints.flatMap((endpoint): HostCard[] => {
    // Loads carry only a name, which without client keys need not be unique.
    const loads = queue?.endpoints.filter((e) => e.name === endpoint.name) ?? [];
    const namesakes = endpoints.filter((e) => e.name === endpoint.name).length;
    const own = {
      endpoint,
      load: loads.length === 1 && namesakes === 1 ? loads[0] : null,
      links: ownLinks(endpoint, links),
    };
    return [own, ...(endpoint.hosts ?? []).map((h) => peerHostCard(h, endpoint, own.load, links))];
  });
  const known = cards.some(
    (c) => c.via || c.endpoint.loaded_models || c.endpoint.host?.version || c.endpoint.paused || c.endpoint.recent || c.links.length > 0 || (c.load && c.load.max_active > 0)
  );
  return known ? cards : cards.filter((c) => c.endpoint.peer);
}

/**
 * Why a host gets no new requests. A hold is a file that one gateway looks at, and no state of
 * the machine, so it says whose it is: by is the linked gateway, if it is not this one's.
 */
export function pausedText(why: string, by?: string): string {
  if (why !== 'held') return why;
  return by ? `paused by ${by}` : 'paused from here';
}

/** What a host is doing that takes no requests because of its model, such as "loading Mid". */
export function modelStateText(state: string, e: Pick<EndpointSummary, 'coming_model' | 'installed_models'>): string {
  // A failed host names the model in its list, if at all.
  const model = e.coming_model || (state === 'failed' ? e.installed_models?.find((m) => m.error)?.model : undefined);
  if (state === 'failed') return model ? `load failed: ${model}` : 'load failed';
  return model ? `${state} ${model}` : state;
}

// The window the server measures the numbers over. The constant is the server's one; the page
// only knows its length, to say whether the window is full or the clock since the start.
const recentWindowS = 300;

/** The title of a host's numbers: the window, and what the host wrote in all where several answers ran at once. */
export function recentTitle(p: RecentPerf): string {
  const window = p.window_s >= recentWindowS ? 'over the last 5 min' : 'since the start';
  // Only where the line says it: a window of answers that all ended in error has write seconds
  // but no turns, and a title claiming a rate there would contradict the line under it.
  return p.total_write_tps === undefined || p.turns === 0 ? window : `${window} · wrote ${speedText(p.total_write_tps)} tok/s in all, running answers included`;
}

/** What the window has done: one strong number with its dimmed words, read, write, turns. */
export function recentParts(p: RecentPerf): { number: string; words: string }[] {
  const parts: { number: string; words: string }[] = [];
  if (p.read_tps !== undefined) parts.push({ number: speedText(p.read_tps), words: 'read tok/s' });
  if (p.write_tps !== undefined) parts.push({ number: speedText(p.write_tps), words: 'write tok/s' });
  parts.push({ number: speedText(p.turns_per_min), words: 'turns/min' });
  return parts;
}

/** The last known speeds of a host and how long ago, for a window with nothing in it, or "". */
export function recentLastText(p: RecentPerf, now: number): string {
  const last = p.last;
  if (!last) return '';
  const speeds: string[] = [];
  if (last.read_tps != null) speeds.push(`${speedText(last.read_tps)} tok/s read`);
  if (last.write_tps != null) speeds.push(`${speedText(last.write_tps)} tok/s write`);
  if (speeds.length === 0) return '';
  const ago = fmtAgo(last.at, now);
  return `last ${speeds.join(' and ')}${ago ? `, ${ago}` : ''}`;
}

/** What a host says when the window has nothing in it. */
export function recentEmptyText(p: RecentPerf): string {
  return p.window_s >= recentWindowS ? 'no turns in the last 5 min' : 'no turns since the start';
}

/** Which linked gateways are from another release than this one, in words, or "". */
export function versionWarning(endpoints: EndpointSummary[], own: string | undefined): string {
  const others = endpoints.filter((e) => e.host?.version_differs).map((e) => `${e.name} has ${e.host?.version}`);
  if (others.length === 0) return '';
  return `Linked gateways run another release than this one${own ? ` (${own})` : ''}: ${others.join(', ')}. They keep working together, but new features need the same release on both sides.`;
}

/** Links that no card shows, so that a host's page stays reachable without its card. */
export function looseLinks(links: SiteLink[], cards: HostCard[]): SiteLink[] {
  return links.filter((l) => !cards.some((c) => c.links.includes(l)));
}

export interface Places {
  own: number;
  others: number;
  reserved: number;
  text: string;
  detail: string;
}

/** How full a host is: percentages for the bar and the same in words. */
export function places(load: EndpointLoad): Places {
  const busy = load.running + load.others;
  const parts: string[] = [];
  if (load.others > 0) parts.push(`${load.others} from elsewhere`);
  if (load.reserved_slots > 0) parts.push(`${load.reserved_slots} reserved for higher ranks`);
  // A soft limit can be exceeded; the bar is then full and shows the shares.
  const scale = Math.max(load.max_active, busy, 1);
  return {
    own: (load.running / scale) * 100,
    others: (load.others / scale) * 100,
    reserved: (Math.max(0, Math.min(load.reserved_slots, load.max_active - busy)) / scale) * 100,
    text: load.max_active > 0 ? `${busy} / ${load.max_active}` : `${busy}`,
    detail: parts.join(' · '),
  };
}

// Mirrors config.QualityModelKey.
export function modelKey(model: string): string {
  return model.toLowerCase().replace(/:latest$/, '');
}

/** "level 2 of 5" from the ranking file, the tier's name without one, else "". */
export function levelText(model: string, tier: string | undefined, ranking: ModelRanking | undefined): string {
  const levels = ranking?.ranking ?? [];
  if (levels.length === 0) return tier ?? '';
  const i = levels.findIndex((models) => models.some((m) => modelKey(m) === modelKey(model)));
  return i < 0 ? 'unranked' : `level ${i + 1} of ${levels.length}`;
}

export interface RankedModel {
  model: string;
  loadedOn: string[];
}
export interface RankingLevel {
  // Its number in the file, which also counts levels without a model that any host has.
  level: number;
  models: RankedModel[];
  tasks: string[];
}

/**
 * The levels, best first, with where each model is loaded and which tasks start there. What no
 * host has is left out. A task that starts at such a level gets the next better one.
 */
export function rankingLevels(ranking: ModelRanking, endpoints: EndpointSummary[]): RankingLevel[] {
  const missing = new Set((ranking.missing_models ?? []).map(modelKey));
  const tasks = Object.entries(ranking.tasks ?? {}).sort(([a], [b]) => a.localeCompare(b));
  const hosts = endpoints.flatMap((e) => [
    { name: e.peer ? `peer ${e.name}` : e.name, loaded: hostsTellModels(e) ? [] : e.loaded_models },
    ...(e.hosts ?? []).map((h) => ({ name: nameVia(h, e), loaded: h.loaded_models })),
  ]);
  const ranked = (model: string): RankedModel => ({
    model,
    loadedOn: hosts
      .filter((h) => (h.loaded ?? []).some((l) => modelKey(l.model) === modelKey(model)))
      .map((h) => h.name),
  });
  const tasksFrom = (models: string[]): string[] =>
    tasks.filter(([, atLeast]) => models.some((m) => modelKey(m) === modelKey(atLeast))).map(([name]) => {
      const tokens = Number(ranking.task_contexts?.[name]) || 0;
      return tokens > 0 ? `${name} · ${contextText(tokens)}` : name;
    });
  const levels: RankingLevel[] = [];
  (ranking.ranking ?? []).forEach((models, i) => {
    const here = models.filter((m) => !missing.has(modelKey(m)));
    if (here.length > 0) levels.push({ level: i + 1, models: here.map(ranked), tasks: [] });
    levels.at(-1)?.tasks.push(...tasksFrom(models));
  });
  for (const level of levels) level.tasks.sort((a, b) => a.localeCompare(b));
  return levels;
}

/** Tasks that no host can answer: neither the model where they start nor a better one is anywhere. */
export function unansweredTasks(ranking: ModelRanking): string[] {
  const missing = new Set((ranking.missing_models ?? []).map(modelKey));
  const levels = ranking.ranking ?? [];
  const first = levels.findIndex((models) => models.some((m) => !missing.has(modelKey(m))));
  const gone = new Set((first < 0 ? levels : levels.slice(0, first)).flat().map(modelKey));
  return Object.entries(ranking.tasks ?? {}).filter(([, atLeast]) => gone.has(modelKey(atLeast))).map(([name]) => name).sort((a, b) => a.localeCompare(b));
}

/** A day that the server names, which is one in UTC. */
export const dayText = (at: string): string => at.slice(0, 10);

/** 262144 as "256K", in the powers of two that context sizes come in. */
export function contextText(tokens: number): string {
  if (tokens < 1024) return `${tokens}`;
  const [size, unit] = tokens < 1024 ** 2 ? [tokens / 1024, 'K'] : [tokens / 1024 ** 2, 'M'];
  return `${Number(size.toFixed(1))}${unit}`;
}

/** What is known about a model that is not loaded, for its tooltip. */
export function installedText(m: InstalledModel): string {
  const parts: string[] = [];
  if (m.error?.message || m.error?.code) parts.push(`last load failed: ${m.error.message || m.error.code}`);
  else if (m.load_failed) parts.push('could not be loaded just now');
  if (m.context) parts.push(`${contextText(m.context)} context`);
  if (m.slots) parts.push(`${m.slots} places`);
  if (m.images !== undefined) parts.push(m.images ? 'reads images' : 'no images');
  if (m.tools === false) parts.push('no tools');
  if (m.thinking === 'always') parts.push('always thinks');
  if (m.quant) parts.push(m.quant);
  if (m.read_tps) parts.push(`reads ${Math.round(m.read_tps)} tokens/s`);
  if (m.write_tps) parts.push(`writes ${speedText(m.write_tps)} tokens/s`);
  if (m.load_s) parts.push(`loads in ${Math.round(m.load_s)}s`);
  return parts.join(' · ');
}

/** Tokens per second, with a decimal only where it matters. */
export function speedText(speed: number): string {
  return speed < 10 ? String(Number(speed.toFixed(1))) : String(Math.round(speed));
}

/** The memory of a host's machine in one line, or "" if it does not say. */
export function hardwareText(host: HostReport | undefined): string {
  const hw = host?.hardware;
  const cards = (hw?.cards ?? []).filter((c) => (c.vram_total ?? 0) > 0);
  const sum = (key: 'vram_total' | 'vram_used' | 'vram_other') => cards.reduce((n, c) => n + (c[key] ?? 0), 0);
  const parts: string[] = [];
  if (cards.length) {
    const other = sum('vram_other');
    parts.push(`cards ${fmtBytes(sum('vram_used'))} of ${fmtBytes(sum('vram_total'))}${other > 0 ? `, ${fmtBytes(other)} by others` : ''}`);
  }
  if (hw?.ram_total) parts.push(`memory ${fmtBytes(Math.max(0, hw.ram_total - (hw.ram_available ?? 0)))} of ${fmtBytes(hw.ram_total)}`);
  return parts.join(' · ');
}

/** The same for each card, for a tooltip. */
export function cardsText(host: HostReport | undefined): string {
  return (host?.hardware?.cards ?? [])
    .map((c) => `${c.name || 'card'}: ${fmtBytes(c.vram_used ?? 0)} of ${fmtBytes(c.vram_total ?? 0)}`)
    .join('\n');
}

/** How far a load is, as "35%" or "about 20s left", or "". */
export function loadText(host: HostReport | undefined, now: number): string {
  const load = host?.load;
  if (!load) return '';
  if (load.share !== undefined) return `${Math.round(load.share * 100)}%`;
  const left = (load.eta_s ?? 0) - (load.since ? (now - Date.parse(load.since)) / 1000 : 0);
  return load.eta_s && left > 0 ? `about ${Math.ceil(left)}s left` : '';
}

/** "10m0s" as Go prints it, without the zeros nobody needs. */
export function shortWait(wait: string): string {
  return wait.replace(/([hm])0s$/, '$1').replace(/h0m$/, 'h');
}

/** Clients to show: with limits or activity; the nameless one only stands for "everybody". */
export function clientLabel(c: ClientLoad): string {
  return c.name || 'everybody (no client keys)';
}
