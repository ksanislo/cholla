import { describe, it, expect } from 'vitest';
import { classesText, endsText, leftOutText, parseRequests, promptText, secondsText, speedText, timesText, timesTitle } from './requests';

describe('parseRequests', () => {
  it('keeps what is not known apart from 0', () => {
    const got = parseRequests({ live: [{ id: 'a', state: 'reading', output_tokens: 0 }], models: [{ model: 'm', host: 'h', count: 2, ends: { answer: 2 } }] });
    expect(got?.live[0].output_tokens).toBe(0);
    expect(got?.live[0].prompt_tokens).toBeUndefined();
    expect(got?.models[0].turn_s).toBeUndefined();
    expect(got?.models[0].classes).toEqual([]);
    expect(got?.tasks).toEqual([]);
  });

  it('refuses another form', () => {
    for (const bad of [null, [], {}, { live: [] }, 'x']) expect(parseRequests(bad)).toBeNull();
  });
});

describe('texts', () => {
  it('shows times and speeds', () => {
    expect([undefined, 0, 2.345, 42.4, 135, 7300].map(secondsText)).toEqual(['—', '0.0s', '2.3s', '42s', '2m 15s', '2h']);
    expect([undefined, 3.14, 1234.5].map(speedText)).toEqual(['—', '3.1', '1,235']);
  });

  it('shows what was cached only if that is known', () => {
    expect(promptText({})).toBe('—');
    expect(promptText({ prompt_tokens: 1200 })).toBe('1,200');
    expect(promptText({ prompt_tokens: 1200, cached_tokens: 0 })).toBe('1,200 (0 cached)');
  });

  it('marks reading times that may include waiting', () => {
    expect(timesText({ wait_s: 1, read_s: 2, write_s: 3, read_may_wait: true, write_may_pause: false })).toBe('1.0s / ≤ 2.0s / 3.0s');
    expect(timesText({ wait_s: 1, read_s: 2, write_s: 3, read_may_wait: false, write_may_pause: false })).toBe('1.0s / 2.0s / 3.0s');
    expect(timesText({ read_may_wait: true, write_may_pause: false })).toBe('— / — / —');
  });

  it('marks writing times that may include pauses', () => {
    const r = { wait_s: 1, read_s: 2, write_s: 3, read_may_wait: false, write_may_pause: true };
    expect(timesText(r)).toBe('1.0s / 2.0s / ≤ 3.0s');
    expect(timesTitle(r)).toContain('paused');
    expect(timesTitle({ read_may_wait: false, write_may_pause: false })).toBeUndefined();
  });

  it('counts how requests ended', () => {
    const ends = { answer: 5, error: 1, client_gone: 2, tool_call: 9 };
    expect(endsText(ends)).toBe('9 tool call, 5 answer, 2 client gone, 1 error');
    expect(leftOutText(ends)).toBe('3 lost');
    expect(leftOutText({ answer: 9, unknown: 2 })).toBe('2 of unknown end');
    expect(leftOutText({ error: 1, unknown: 2 })).toBe('1 lost, 2 of unknown end');
    expect(leftOutText({ answer: 9 })).toBe('');
    expect(classesText([{ class: '<8k', count: 3, ends: {}, write_tps: 50 }])).toBe('<8k to read: 3, turn —, read —/s, write 50/s');
  });
});
