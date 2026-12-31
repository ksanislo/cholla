// Pure view logic for the fleet cards: hosts, clients and the model ranking.
// Every name in here comes from a host or a file, so it is only ever rendered
// as text, and links are checked again although the backend has done so.
import type { ClientLoad, DashboardSettings, EndpointLoad, EndpointSummary, InstalledModel, ModelRanking, QueueStats, SiteLink } from './types';
import { guarded, isObj, num, str } from './runtime';

const list = (v: unknown): Record<string, unknown>[] => (Array.isArray(v) ? v.filter(isObj) : []);

export const parseQueue = guarded((raw: unknown): QueueStats | null => {
  if (!isObj(raw) || typeof raw.enabled !== 'boolean') return null;
  return {
    enabled: raw.enabled,
    max_wait: str(raw.max_wait),
    waiting: num(raw.waiting),
    longest_wait_ms: num(raw.longest_wait_ms),
    clients: list(raw.clients).map((c) => ({
      name: str(c.name),
      running: num(c.running),
      waiting: num(c.waiting),
      max_concurrent: num(c.max_concurrent),
      longest_wait_ms: num(c.longest_wait_ms),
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
  endpoint: EndpointSummary;
  load: EndpointLoad | null;
  links: SiteLink[];
}

/** The hosts, or none when nothing is known of them beyond what the herd table shows. */
export function hostCards(endpoints: EndpointSummary[], queue: QueueStats | null, links: SiteLink[]): HostCard[] {
  const cards = endpoints.map((endpoint) => {
    // Loads carry only a name, which without client keys need not be unique.
    const loads = queue?.endpoints.filter((e) => e.name === endpoint.name) ?? [];
    const namesakes = endpoints.filter((e) => e.name === endpoint.name).length;
    return {
      endpoint,
      load: loads.length === 1 && namesakes === 1 ? loads[0] : null,
      links: links.filter((l) => l.endpoint !== '' && l.endpoint === endpoint.name),
    };
  });
  const known = cards.some(
    (c) => c.endpoint.loaded_models || c.endpoint.paused || c.links.length > 0 || (c.load && c.load.max_active > 0)
  );
  return known ? cards : [];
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
  missing: boolean;
}
export interface RankingLevel {
  models: RankedModel[];
  tasks: string[];
}

/** The levels, best first, with where each model is loaded and which tasks start there. */
export function rankingLevels(ranking: ModelRanking, endpoints: EndpointSummary[]): RankingLevel[] {
  const missing = new Set((ranking.missing_models ?? []).map(modelKey));
  const tasks = Object.entries(ranking.tasks ?? {}).sort(([a], [b]) => a.localeCompare(b));
  return (ranking.ranking ?? []).map((models) => ({
    models: models.map((model) => ({
      model,
      loadedOn: endpoints
        .filter((e) => (e.loaded_models ?? []).some((l) => modelKey(l.model) === modelKey(model)))
        .map((e) => e.name),
      missing: missing.has(modelKey(model)),
    })),
    tasks: tasks.filter(([, atLeast]) => models.some((m) => modelKey(m) === modelKey(atLeast))).map(([name]) => {
      const tokens = Number(ranking.task_contexts?.[name]) || 0;
      return tokens > 0 ? `${name} · ${contextText(tokens)}` : name;
    }),
  }));
}

/** 262144 as "256K", in the powers of two that context sizes come in. */
export function contextText(tokens: number): string {
  if (tokens < 1024) return `${tokens}`;
  const [size, unit] = tokens < 1024 ** 2 ? [tokens / 1024, 'K'] : [tokens / 1024 ** 2, 'M'];
  return `${Number(size.toFixed(1))}${unit}`;
}

/** What is known about a model that is not loaded, for its tooltip. */
export function installedText(m: InstalledModel): string {
  const parts: string[] = [];
  if (m.load_failed) parts.push('could not be loaded just now');
  if (m.context) parts.push(`${contextText(m.context)} context`);
  if (m.slots) parts.push(`${m.slots} places`);
  if (m.images !== undefined) parts.push(m.images ? 'reads images' : 'no images');
  if (m.quant) parts.push(m.quant);
  if (m.load_s) parts.push(`loads in ${Math.round(m.load_s)}s`);
  return parts.join(' · ');
}

/** "10m0s" as Go prints it, without the zeros nobody needs. */
export function shortWait(wait: string): string {
  return wait.replace(/([hm])0s$/, '$1').replace(/h0m$/, 'h');
}

/** Clients to show: with limits or activity; the nameless one only stands for "everybody". */
export function clientLabel(c: ClientLoad): string {
  return c.name || 'everybody (no client keys)';
}
