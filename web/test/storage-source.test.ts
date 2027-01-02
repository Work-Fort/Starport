// @vitest-environment node
// SPDX-License-Identifier: Apache-2.0
// No source file of the UI names a browser storage. The code is parsed, so
// that comments and the text on a page may use words such as "caches".
import { parseSync } from 'vite';
import { describe, expect, it } from 'vitest';

const sources = import.meta.glob<string>(['../src/**/*', '../index.html'], { eager: true, query: '?raw', import: 'default' });

const NAMES = new Set(['localStorage', 'sessionStorage', 'indexedDB', 'caches', 'cookie', 'cookieStore']);
const TEXT = /\b(?:localStorage|sessionStorage|indexedDB|cookieStore|document\s*\.\s*cookie|caches)\b/g;

/** The banned names in a file, each with its line. */
function banned(file: string, source: string): string[] {
  const found: string[] = [];
  const add = (name: string, at: number) => found.push(`${file}:${source.slice(0, at).split('\n').length} ${name}`);
  if (!/\.[cm]?[jt]sx?$/.test(file)) {
    for (const match of source.matchAll(TEXT)) add(match[0], match.index);
    return found;
  }
  const { program, errors } = parseSync(file, source);
  if (errors.length) throw new Error(`${file}: ${errors[0]!.message}`);
  const visit = (node: any): void => {
    if (Array.isArray(node)) return node.forEach(visit);
    if (!node || typeof node !== 'object') return;
    // A name, or a string as in window['localStorage'].
    const name = node.type === 'Identifier' ? node.name : node.type === 'Literal' ? node.value : node.type === 'TemplateElement' ? node.value.cooked : undefined;
    if (NAMES.has(name)) add(name, node.start);
    Object.values(node).forEach(visit);
  };
  visit(program);
  return found;
}

describe('the source', () => {
  it('uses no browser storage', () => {
    expect(Object.keys(sources)).toEqual(expect.arrayContaining(['../index.html', '../src/index.tsx', '../src/app.tsx', '../src/route.ts']));
    expect(Object.entries(sources).flatMap(([file, source]) => banned(file, source))).toEqual([]);
  });

  it.each([
    ['localStorage.getItem("a")', 'localStorage'],
    ['window.sessionStorage.clear()', 'sessionStorage'],
    ['globalThis?.indexedDB', 'indexedDB'],
    ['caches.open("a")', 'caches'],
    ['window.caches', 'caches'],
    ['globalThis["caches"]', 'caches'],
    ['window[`localStorage`]', 'localStorage'],
    ['const { localStorage: kept } = window', 'localStorage'],
    ['document.cookie = "a=b"', 'cookie'],
    ['const a = "https://example.com"; document.cookie', 'cookie'],
    ['const a = <p title={localStorage.a}>a</p>', 'localStorage'],
  ])('would be refused with %s', (code, name) => {
    expect(banned('a.tsx', `\n${code}`)).toEqual([`a.tsx:2 ${name}`]);
  });

  it('may use the words in comments and on a page', () => {
    expect(banned('a.tsx', '// It caches, without localStorage.\nconst a = <p>caches a cookie</p>; /* document.cookie */')).toEqual([]);
  });

  it('would be refused with a script in the page', () => {
    expect(banned('index.html', '<script>\nlocalStorage.a = 1;\ndocument.cookie = "a";\n</script>')).toEqual(['index.html:2 localStorage', 'index.html:3 document.cookie']);
  });
});
