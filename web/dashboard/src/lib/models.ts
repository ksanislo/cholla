// Pure view logic for the Models page. Names and labels come from hosts, so they are only
// ever rendered as text.
import { contextText, dayText, installedText, pausedText } from './fleet';
import type { CatalogueHost, ModelHost, ModelMark, ModelSummary } from './types';

/** "35B" as a number to sort by, 0 if unknown. A mixture such as "8x7B" is the product. */
export function paramCount(params: string | undefined): number {
  const m = String(params ?? '').match(/^(?:(\d+)x|e)?([\d.]+)\s*([kmbt])?/i);
  if (!m) return 0;
  const unit = { k: 1e3, m: 1e6, b: 1e9, t: 1e12 }[(m[3] ?? 'b').toLowerCase()] ?? 1;
  return Number(m[1] ?? 1) * parseFloat(m[2]) * unit || 0;
}

const contexts = (m: ModelSummary): number[] => (m.hosts ?? []).map((h) => h.context ?? 0).filter((n) => n > 0);

/** The longest chat that the hosts take, as one number or as "least–most". */
export function contextRange(m: ModelSummary): string {
  const known = contexts(m);
  if (!known.length) return '';
  const [least, most] = [contextText(Math.min(...known)), contextText(Math.max(...known))];
  return least === most ? least : `${least}–${most}`;
}

export const largestContext = (m: ModelSummary): number | undefined => Math.max(0, ...contexts(m)) || undefined;

/** "19.56 GB" in bytes, or undefined. */
export function sizeBytes(size: string | undefined): number | undefined {
  const m = String(size ?? '').match(/^([\d.]+)\s*(B|KB|MB|GB|TB|PB)$/);
  return m ? parseFloat(m[1]) * 1024 ** ['B', 'KB', 'MB', 'GB', 'TB', 'PB'].indexOf(m[2]) : undefined;
}

export interface MarkText {
  /** What the host has, in one or two words. */
  text: string;
  /** The rest, on a second line. */
  more: string;
  /** All that is known, for a tooltip. */
  title: string;
  /** For sorting: the more it can be used, the higher. undefined is not known. */
  order: number | undefined;
}

/** What a cell of the table says. host is what else the endpoint says about the model there. */
export function markText(mark: ModelMark | undefined, on: CatalogueHost, host?: ModelHost): MarkText {
  const more = host ? installedText({ ...host, model: '' }) : '';
  const cell = (text: string, second: string, title: string, order: number | undefined): MarkText => ({
    text, more: second, title: [title, more].filter(Boolean).join(' · '), order,
  });
  switch (mark?.kept_away) {
    case 'model_filter':
      return cell('kept away', 'model filter', `The endpoint's model_filter keeps it from requests${mark.rule ? ` (${mark.rule})` : ''}`, 1);
    case 'own_name':
      return cell('left out', 'name used here', 'The linked gateway uses this name, but it means something of your own here, so it is not asked for it. model_aliases can name its model', 1);
    case 'only_when_loaded':
      return cell('installed', 'not loaded for requests', 'The endpoint has only_when_loaded, so that no request makes it load this', 2);
    case 'load_failed':
      return cell('load failed', '', 'It could not be loaded lately', 1.5);
  }
  switch (mark?.state) {
    case 'loaded': {
      if (on.paused) return cell('loaded', pausedText(on.paused, on.paused_by), on.paused === 'held' && !on.paused_by ? 'Loaded, but this Cholla sends the endpoint no new requests' : 'Loaded, but the endpoint takes no new requests', 5);
      const free = mark.free === undefined ? '' : mark.free > 0 ? `${mark.free} free` : 'full';
      return cell('loaded', free, mark.free === undefined ? 'Loaded' : `Loaded, with ${mark.free} free place${mark.free === 1 ? '' : 's'}`, 6 + (mark.free ?? 0));
    }
    case 'loading':
      return cell('loading', '', 'It is being loaded', 4);
    case 'available':
      return cell('there', '', 'The endpoint lists it, and does not say whether it is loaded', 3.5);
    case 'installed':
      return cell('installed', '', on.peer ? 'On an endpoint of the linked gateway, not loaded' : 'Installed, not loaded', 3);
    case 'offline':
      return cell('offline', '', 'It was there when the endpoint was last seen', 0.5);
    case 'absent':
      return cell('no', '', on.peer ? 'The linked gateway does not offer it' : 'Not on this endpoint', 0);
  }
  return cell('?', '', on.lists === 'loaded' ? 'Not known: this endpoint lists only the model that it runs' : 'Not known: the endpoint has not listed its models', undefined);
}

/** Why a host takes no requests at the moment, or "". */
export function hostNote(h: CatalogueHost): string {
  if (h.status !== 'healthy' && h.paused !== 'loading' && h.paused !== 'switching') return h.status;
  return h.paused ? pausedText(h.paused, h.paused_by) : '';
}

/**
 * The columns of the table: every host, but no linked gateway whose hosts have columns of their
 * own. Those get what is set here for the gateway, since that keeps requests from them.
 */
export function shownHosts(all: CatalogueHost[]): ShownHost[] {
  return all.flatMap((h, index): ShownHost[] => {
    if (h.peer && all.some((o) => o.via_id === h.id)) return [];
    const link = h.via_id ? all.findIndex((o) => o.id === h.via_id) : -1;
    if (link < 0) return [{ host: h, index }];
    const { paused, clients, all_clients, model_filter, only_when_loaded } = all[link];
    const alone = all.filter((o) => o.via_id === h.via_id).length === 1;
    const paused_by = h.paused === 'held' && paused !== 'held' ? `peer ${h.via}` : undefined;
    return [{ host: { ...h, paused: h.paused || paused, paused_by, clients, all_clients, model_filter, only_when_loaded }, index, link, alone }];
  });
}

export interface ShownHost {
  host: CatalogueHost;
  /** Of its mark in every model. */
  index: number;
  /** The same for its linked gateway, and whether it is the only host there. */
  link?: number;
  alone?: boolean;
}

const HAS_IT: (ModelMark['state'] | undefined)[] = ['loaded', 'installed', 'loading', 'available'];

/** What a host has of a model, and why requests from here cannot use it there. */
export function markOf(marks: ModelMark[], on: ShownHost): ModelMark | undefined {
  const mark = marks[on.index];
  const link = on.link === undefined ? undefined : marks[on.link];
  if (!link) return mark;
  if (HAS_IT.includes(mark?.state)) {
    const kept = link.kept_away === 'own_name' || link.kept_away === 'model_filter';
    return kept ? { ...mark, state: mark.state, kept_away: link.kept_away, rule: link.rule } : mark;
  }
  // The gateway offers it under a name that its hosts do not know, such as an alias there.
  if (!HAS_IT.includes(link.state)) return mark;
  return on.alone ? link : { state: 'unknown' };
}

/** What tells a linked gateway, and a host behind one, from an own host of the same name, or "". */
export const placeNote = (h: CatalogueHost): string => (h.via ? `via peer ${h.via}` : h.peer ? 'peer' : '');

/**
 * The same for the table of hosts, where a host behind a linked gateway is one like the others
 * and only says where it is if another one has its name.
 */
export const twinNote = (h: CatalogueHost, all: CatalogueHost[]): string =>
  h.via && all.filter((o) => o.name === h.name).length === 1 ? '' : placeNote(h);

/** Who may use a host. */
export const clientsText = (h: CatalogueHost): string =>
  !h.clients?.length ? 'none' : h.all_clients && h.clients.length > 1 ? 'all clients' : h.clients.join(', ');

/** The line below the host's name in the table. */
export const columnNote = (h: CatalogueHost): string => [placeNote(h), hostNote(h)].filter(Boolean).join(', ');

const COVERS = {
  installed: 'all that it has',
  loaded: 'only the model it runs, not what else is installed',
  offered: 'what the linked gateway offers over all its endpoints',
};
export const coversText = (h: CatalogueHost): string => ((h.lists && COVERS[h.lists]) || 'nothing so far') + (h.models_from ? `, as of ${dayText(h.models_from)}: not seen since this Cholla was started` : '');

/** The settings of a host that keep models from requests. */
export function settingsText(h: CatalogueHost): string {
  const { include, exclude } = h.model_filter ?? {};
  return [
    include?.length && `only ${include.join(', ')}`,
    exclude?.length && `not ${exclude.join(', ')}`,
    h.only_when_loaded && 'never loads for a request',
  ].filter(Boolean).join(' · ');
}
