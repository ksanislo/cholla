import { describe, it, expect } from 'vitest';
import { allowedText, endpointsUp, hostCards, isLink, isWebUrl, levelText, looseLinks, modelStateText, parseQueue, parseSettings, partyOf, partyText, places, rankingLevels, shortWait, typeText, unansweredTasks } from './fleet';
import type { EndpointSummary, ModelRanking, SiteLink } from './types';

const host = (name: string, extra: Partial<EndpointSummary> = {}): EndpointSummary => ({
  name, id: name, type: 'openai', status: 'healthy', health_check: '', success_rate: 'N/A', url: '', priority: 1,
  model_count: 1, request_count: 0, min_latency_ms: 0, max_latency_ms: 0, active_connections: 0, ...extra,
});
const load = (name: string, extra = {}) => ({ name, running: 0, others: 0, max_active: 4, reserved_slots: 0, ...extra });

describe('fleet payloads', () => {
  it('accepts a queue without optional parts and refuses a broken one', () => {
    expect(parseQueue({ enabled: false, clients: [], endpoints: [], waiting: 0 })).toMatchObject({ enabled: false, clients: [], max_wait: '' });
    expect(parseQueue({ enabled: true, clients: [{ name: 7 }] })).toBeNull();
    expect(parseQueue({})).toBeNull();
  });

  it('keeps only http(s) links', () => {
    const urls = ['https://a.example', 'http://a.example/x', 'javascript:alert(1)', 'data:text/html,x', '//a.example', 'JaVaScRiPt:1'];
    expect(urls.filter(isWebUrl)).toEqual(urls.slice(0, 2));
    expect(parseSettings({ links: urls.map((url) => ({ name: 'x', url })) })?.links).toHaveLength(2);
    expect(parseSettings({ links: null })).toEqual({ title: '', links: [] });
  });
});

describe('endpointsUp', () => {
  it('counts the endpoints behind a link, and never the link', () => {
    const north = host('north', { peer: true, hosts: [host('gpu-1'), host('gpu-2', { status: 'offline' })] });
    expect(endpointsUp([host('own'), north])).toEqual({ up: 2, total: 3 });
    expect(endpointsUp([host('own'), { ...north, status: 'offline' }])).toEqual({ up: 1, total: 1 });
    expect(endpointsUp([host('own'), host('silent', { peer: true })])).toEqual({ up: 1, total: 1 });
  });
});

describe('hostCards', () => {
  it('shows nothing when no feature has anything to say', () => {
    expect(hostCards([host('a')], null, [])).toEqual([]);
    expect(hostCards([host('a')], parseQueue({ enabled: false, endpoints: [load('a', { max_active: 0 })] }), [])).toEqual([]);
  });

  it('always shows linked gateways, and calls them so', () => {
    const peer = host('p', { peer: true });
    expect(hostCards([host('a'), peer], null, []).map((c) => c.endpoint.name)).toEqual(['p']);
    expect([typeText(peer), typeText(host('a'))]).toEqual(['peer', 'openai']);
  });

  it('does not guess which of two namesakes a load belongs to', () => {
    const queue = parseQueue({ enabled: true, endpoints: [load('a')] });
    expect(hostCards([host('a', { loaded_models: [] }), host('a', { id: 'b' })], queue, []).map((c) => c.load)).toEqual([null, null]);
  });

  it('links to the page that the gateway passes on, unless the config has a link', () => {
    const links = (page: string, set: SiteLink[] = []) => hostCards([host('a b', { page })], null, set).flatMap((c) => c.links);
    expect(links('/a%20b/')).toEqual([{ name: 'a b', url: '/a%20b/', endpoint: 'a b' }]);
    const own = [{ name: 'A', url: 'https://a.example', endpoint: 'a b' }];
    expect(links('/a%20b/', own)).toEqual(own);
    for (const page of ['//evil.example/', 'https://evil.example/', 'javascript:alert(1)', '/a/b/', '/\\evil/', '/', '']) expect(links(page)).toEqual([]);
  });

  it('puts links on their host, and the rest on top', () => {
    const links = [{ name: 'A', url: 'https://a.example', endpoint: 'a' }, { name: 'Docs', url: 'https://d.example', endpoint: '' }];
    const cards = hostCards([host('a')], null, links);
    expect(cards[0].links).toEqual([links[0]]);
    expect(looseLinks(links, cards)).toEqual([links[1]]);
    expect(looseLinks(links, [])).toEqual(links);
  });
});

describe('places', () => {
  it('adds up to the whole bar, also over the limit', () => {
    const p = places(load('a', { running: 1, others: 1, reserved_slots: 1 }));
    expect([p.own, p.others, p.reserved, p.text]).toEqual([25, 25, 25, '2 / 4']);
    expect(p.detail).toBe('1 from elsewhere · 1 reserved for higher ranks');
    const over = places(load('a', { running: 6, others: 2, reserved_slots: 1 }));
    expect(over.own + over.others + over.reserved).toBe(100);
    expect(places(load('a', { max_active: 0, running: 2 })).text).toBe('2');
  });
});

describe('modelStateText', () => {
  it('names the model that is coming, or that could not be loaded', () => {
    expect(modelStateText('loading', { coming_model: 'Mid' })).toBe('loading Mid');
    expect(modelStateText('failed', { coming_model: 'Mid' })).toBe('load failed: Mid');
    const installed = [{ model: 'Small' }, { model: 'Big', error: { message: 'no room' } }];
    expect(modelStateText('failed', { installed_models: installed })).toBe('load failed: Big');
    expect(modelStateText('failed', {})).toBe('load failed');
    expect(modelStateText('blocked', { installed_models: installed })).toBe('blocked');
  });
});

describe('ranking', () => {
  const ranking: ModelRanking = {
    loaded_at: '', file: 'r.yaml', ranking: [['Big'], ['Mid', 'mid-code:latest']],
    tasks: { default: 'Mid', coding: 'mid-code', best: 'Big' }, task_contexts: { best: 262144 },
  };
  it('names levels, whatever the spelling', () => {
    expect(levelText('MID-code', 'Mid', ranking)).toBe('level 2 of 2');
    expect(levelText('other', 'unranked', ranking)).toBe('unranked');
    expect(levelText('x', 'agent', undefined)).toBe('agent');
    expect(levelText('x', undefined, undefined)).toBe('');
  });
  it('joins tasks and hosts to levels', () => {
    const loaded = [{ model: 'mid', in_use: false, downgradable: false }];
    const [big, mid] = rankingLevels(ranking, [host('a', { loaded_models: loaded })]);
    expect([big.level, big.tasks, big.models[0].loadedOn]).toEqual([1, ['best · 256K'], []]);
    expect([mid.level, mid.tasks, mid.models[0].loadedOn, mid.models[1].loadedOn]).toEqual([2, ['coding', 'default'], ['a'], []]);
  });
  it('leaves out what no host has, and keeps its tasks with the next better level', () => {
    const without = (...missing_models: string[]) => rankingLevels({ ...ranking, missing_models }, []).map((l) => [l.level, l.models.map((m) => m.model), l.tasks]);
    expect(without('big')).toEqual([[2, ['Mid', 'mid-code:latest'], ['coding', 'default']]]);
    expect(without('Mid')).toEqual([[1, ['Big'], ['best · 256K']], [2, ['mid-code:latest'], ['coding', 'default']]]);
    expect(without('Mid', 'mid-code')).toEqual([[1, ['Big'], ['best · 256K', 'coding', 'default']]]);
    expect(without('Big', 'Mid', 'mid-code')).toEqual([]);
    const unanswered = (...missing_models: string[]) => unansweredTasks({ ...ranking, missing_models });
    expect([unanswered(), unanswered('big'), unanswered('Mid', 'mid-code'), unanswered('Big', 'Mid', 'mid-code')]).toEqual([[], ['best'], [], ['best', 'coding', 'default']]);
  });
  it('shortens waits', () => {
    expect(['10m0s', '1h0m0s', '1h5m0s', '30s', '1m30s'].map(shortWait)).toEqual(['10m', '1h', '1h5m', '30s', '1m30s']);
  });
});

describe('a name on its own', () => {
  it('is a link only where the endpoints list says the peer is one', () => {
    const all = [host('north', { peer: true }), host('gpu-1')];
    expect([isLink('north', all), isLink('gpu-1', all), isLink('gone', all), isLink('', all)]).toEqual([true, false, false, false]);
  });
});

describe('a linked gateway with one host', () => {
  const behind = (name: string) => ({ id: name, name, type: 'saguaro', status: 'healthy' });

  it('is called by the name of that host, but not when it has several, or a namesake', () => {
    const one = host('north', { peer: true, hosts: [behind('gpu')] });
    const two = host('south', { peer: true, hosts: [behind('gpu'), behind('other')] });
    const name = (n: string, all = [one, two, host('own')]) => partyText(partyOf(n, all));
    expect(['north', 'south', 'own', 'gone'].map((n) => name(n))).toEqual(['gpu (via peer north)', 'south', 'own', 'gone']);
    expect(name('north', [one, host('north', { id: 'z' })])).toBe('north');
    expect(allowedText(one, load('north', { max_active: 2, running: 0 }))).toBe('you may use 2');
    expect(allowedText(two, load('south', { max_active: 2, running: 1, reserved_slots: 1 }))).toBe('you may use 2, 1 in use, 1 reserved for higher ranks, shared by 2 hosts');
    expect(allowedText(one, load('north', { max_active: 0 }))).toBe('');
    expect(allowedText(one, null)).toBe('');
  });
});
