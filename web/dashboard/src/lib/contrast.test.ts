import { readFileSync } from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { describe, it, expect } from 'vitest';

// Read from the stylesheet, so that these checks cannot drift from what is shown.
const css = readFileSync(path.join(path.dirname(fileURLToPath(import.meta.url)), '../app.css'), 'utf8');
function palette(theme: 'light' | 'dark'): Record<string, string> {
  const block = css.slice(css.indexOf(`:root[data-theme='${theme}']`)).split('}')[0];
  return Object.fromEntries(
    [...block.matchAll(/--([a-z-]+):\s*(#[0-9a-f]{6})/g)].map((m) => [m[1].replace(/-./g, (c) => c[1].toUpperCase()), m[2]])
  );
}
const LIGHT = palette('light');
const DARK = palette('dark');

function channel(hex: string): [number, number, number] {
  const h = hex.replace('#', '');
  return [parseInt(h.slice(0, 2), 16), parseInt(h.slice(2, 4), 16), parseInt(h.slice(4, 6), 16)];
}

function luminance(hex: string): number {
  const [r, g, b] = channel(hex).map((v) => {
    const s = v / 255;
    return s <= 0.03928 ? s / 12.92 : Math.pow((s + 0.055) / 1.055, 2.4);
  });
  return 0.2126 * r + 0.7152 * g + 0.0722 * b;
}

function ratio(a: string, b: string): number {
  const la = luminance(a);
  const lb = luminance(b);
  const [hi, lo] = la > lb ? [la, lb] : [lb, la];
  return (hi + 0.05) / (lo + 0.05);
}

const AA_NORMAL = 4.5; // body text here is 13px or smaller, so we hold everything to 4.5

describe('WCAG AA contrast', () => {
  describe('light theme', () => {
    const cases: Array<[string, string, string]> = [
      ['text on bg', LIGHT.text, LIGHT.bg],
      ['text on elevated', LIGHT.text, LIGHT.bgElevated],
      ['text on inset', LIGHT.text, LIGHT.bgInset],
      ['dim text on bg', LIGHT.textDim, LIGHT.bg],
      ['accent on bg', LIGHT.accent, LIGHT.bg],
      ['accent on elevated', LIGHT.accent, LIGHT.bgElevated],
      ['green status on bg', LIGHT.green, LIGHT.bg],
      ['amber status on bg', LIGHT.amber, LIGHT.bg],
      ['red status on bg', LIGHT.red, LIGHT.bg],
    ];
    for (const [name, fg, bg] of cases) {
      it(`${name} meets AA (${ratio(fg, bg).toFixed(2)}:1)`, () => {
        expect(ratio(fg, bg)).toBeGreaterThanOrEqual(AA_NORMAL);
      });
    }
    // text-faint is also used for normal-size prose (the footer line is
    // 11.2px/400), so it must clear the full 4.5:1 floor, not just the
    // large-text/UI threshold.
    it('faint text on bg meets AA for normal-size text (footer)', () => {
      expect(ratio(LIGHT.textFaint, LIGHT.bg)).toBeGreaterThanOrEqual(AA_NORMAL);
    });

    // Status tags render as coloured text on a tinted background of the same
    // hue, not on the page background, so that is the pairing that must pass.
    it('green status tag text on its tinted background meets AA', () => {
      expect(ratio(LIGHT.green, LIGHT.greenBg)).toBeGreaterThanOrEqual(AA_NORMAL);
    });
    it('amber status tag text on its tinted background meets AA', () => {
      expect(ratio(LIGHT.amber, LIGHT.amberBg)).toBeGreaterThanOrEqual(AA_NORMAL);
    });
    it('red status tag text on its tinted background meets AA', () => {
      expect(ratio(LIGHT.red, LIGHT.redBg)).toBeGreaterThanOrEqual(AA_NORMAL);
    });

    // Footer attribution link (item 13) renders on the footer's bg, which
    // is the page background, not a tinted surface.
    it('footer link on bg meets AA', () => {
      expect(ratio(LIGHT.link, LIGHT.bg)).toBeGreaterThanOrEqual(AA_NORMAL);
    });
  });

  describe('dark theme', () => {
    const cases: Array<[string, string, string]> = [
      ['text on bg', DARK.text, DARK.bg],
      ['text on elevated', DARK.text, DARK.bgElevated],
      ['text on inset', DARK.text, DARK.bgInset],
      ['dim text on bg', DARK.textDim, DARK.bg],
      ['accent on bg', DARK.accent, DARK.bg],
      ['accent on elevated', DARK.accent, DARK.bgElevated],
      ['green status on bg', DARK.green, DARK.bg],
      ['amber status on bg', DARK.amber, DARK.bg],
      ['red status on bg', DARK.red, DARK.bg],
    ];
    for (const [name, fg, bg] of cases) {
      it(`${name} meets AA (${ratio(fg, bg).toFixed(2)}:1)`, () => {
        expect(ratio(fg, bg)).toBeGreaterThanOrEqual(AA_NORMAL);
      });
    }
    it('faint text on bg meets AA for normal-size text (footer)', () => {
      expect(ratio(DARK.textFaint, DARK.bg)).toBeGreaterThanOrEqual(AA_NORMAL);
    });

    it('green status tag text on its tinted background meets AA', () => {
      expect(ratio(DARK.green, DARK.greenBg)).toBeGreaterThanOrEqual(AA_NORMAL);
    });
    it('amber status tag text on its tinted background meets AA', () => {
      expect(ratio(DARK.amber, DARK.amberBg)).toBeGreaterThanOrEqual(AA_NORMAL);
    });
    it('red status tag text on its tinted background meets AA', () => {
      expect(ratio(DARK.red, DARK.redBg)).toBeGreaterThanOrEqual(AA_NORMAL);
    });

    it('footer link on bg meets AA', () => {
      expect(ratio(DARK.link, DARK.bg)).toBeGreaterThanOrEqual(AA_NORMAL);
    });
  });
});

// CIE76 distance in Lab: about 2 is just visible, 20 is plainly another colour.
function lab(hex: string): number[] {
  const [r, g, b] = channel(hex).map((v) => {
    const s = v / 255;
    return s <= 0.04045 ? s / 12.92 : Math.pow((s + 0.055) / 1.055, 2.4);
  });
  const f = (v: number) => (v > 0.008856 ? Math.cbrt(v) : 7.787 * v + 16 / 116);
  const x = f((0.4124 * r + 0.3576 * g + 0.1805 * b) / 0.95047);
  const y = f(0.2126 * r + 0.7152 * g + 0.0722 * b);
  const z = f((0.0193 * r + 0.1192 * g + 0.9505 * b) / 1.08883);
  return [116 * y - 16, 500 * (x - y), 200 * (y - z)];
}
function distance(a: string, b: string): number {
  const other = lab(b);
  return Math.hypot(...lab(a).map((v, i) => v - other[i]));
}

describe('status colours', () => {
  for (const [name, p] of [['light', LIGHT], ['dark', DARK]] as const) {
    const pairs = [['green', 'accent'], ['green', 'amber'], ['green', 'red'], ['amber', 'red'], ['amber', 'accent'], ['red', 'accent']];
    for (const [a, b] of pairs) {
      it(`${name}: ${a} differs from ${b} (${distance(p[a], p[b]).toFixed(0)})`, () => {
        expect(distance(p[a], p[b])).toBeGreaterThanOrEqual(20);
      });
    }
    for (const fg of ['text', 'textDim', 'textFaint', 'accent', 'link', 'green', 'amber', 'red']) {
      for (const bg of ['bg', 'bgElevated', 'bgHeader', 'bgInset']) {
        it(`${name}: ${fg} on ${bg} meets AA (${ratio(p[fg], p[bg]).toFixed(2)}:1)`, () => {
          expect(ratio(p[fg], p[bg])).toBeGreaterThanOrEqual(AA_NORMAL);
        });
      }
    }
  }
});
