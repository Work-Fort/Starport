// SPDX-License-Identifier: Apache-2.0
// That the guard of storage-guard.ts is in place while the UI runs. It is in
// every other test of the UI too, which go through all of its pages.
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { mount, unmount } from '../src/index';
import { BANNED, takeAttempts } from './storage-guard';

const files = import.meta.glob<any>('../public/**/*.json', { eager: true, import: 'default' });
const { fixtures } = files['../public/mfe-verify.json'] as { fixtures: { path: string; file: string }[] };

let el: HTMLElement;
/** Runs in the UI, at each of its requests. */
let during: () => void;

beforeEach(() => {
  el = document.body.appendChild(document.createElement('div'));
  during = () => {};
  vi.stubGlobal('fetch', async (url: string) => {
    during();
    const known = fixtures.find((f) => f.path === url.split('?')[0]);
    return known ? Response.json(files[`../public/mfe-verify/fixtures/${known.file}`]) : Response.json({}, { status: 404 });
  });
});

afterEach(() => {
  unmount(el);
  el.remove();
  vi.unstubAllGlobals();
  window.history.replaceState(null, '', '/');
});

const open = () => mount(el, { connected: true, route: '/starport' });

describe('browser storage', () => {
  it.each(BANNED)('throws on any access to %s', (name) => {
    expect(() => (globalThis as any)[name]).toThrow(`${name} is banned`);
    expect(() => (window as any)[name]).toThrow(`${name} is banned`);
    expect(() => (document.defaultView as any)[name]).toThrow(`${name} is banned`);
    expect(() => { (window as any)[name] = {}; }).toThrow(`${name} is banned`);
    expect(takeAttempts()).toEqual([name, name, name, name]);
  });

  it('throws on any access to document.cookie', () => {
    expect(() => document.cookie).toThrow('document.cookie is banned');
    expect(() => { document.cookie = 'a=b'; }).toThrow('document.cookie is banned');
    expect(takeAttempts()).toEqual(['document.cookie', 'document.cookie']);
  });

  it('is noticed in the mounted UI, also when the error is caught', async () => {
    during = () => { localStorage.setItem('a', 'b'); };
    open();
    await vi.waitFor(() => expect(el.childElementCount).toBeGreaterThan(0));
    await vi.waitFor(() => expect(takeAttempts()).toContain('localStorage'));
    unmount(el);
    takeAttempts();
  });

  it('is not used to mount the UI, search, open an installation and change its tab', async () => {
    open();
    await vi.waitFor(() => expect(el.querySelectorAll('void-card-grid > void-card')).toHaveLength(2));
    el.querySelector('void-input')!.dispatchEvent(new CustomEvent('void-input', { detail: { value: 'wiki' }, bubbles: true }));
    await vi.waitFor(() => expect(el.querySelectorAll('void-card-grid > void-card')).toHaveLength(1));
    el.querySelector<HTMLElement>('void-card-title a')!.click();
    await vi.waitFor(() => expect(el.querySelector('void-tabs')).not.toBeNull());
    el.querySelector('void-tabs')!.dispatchEvent(new CustomEvent('void-change', { detail: { value: 'revisions' }, bubbles: true }));
    await vi.waitFor(() => expect(window.location.search).toBe('?tab=revisions'));
    unmount(el);
    expect(takeAttempts()).toEqual([]);
  });
});
