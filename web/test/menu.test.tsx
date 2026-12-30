// SPDX-License-Identifier: Apache-2.0
// The menu of an installation with the real Void components, as a person with
// a keyboard or a pointer uses it.
import '@voidable/ui';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { mount, unmount } from '../src/index';

// What jsdom lacks of the form controls, which these tests don't use.
Object.assign(ElementInternals.prototype, { setFormValue() {}, setValidity() {} });

const files = import.meta.glob<any>('../public/**/*.json', { eager: true, import: 'default' });
const { fixtures } = files['../public/mfe-verify.json'] as { fixtures: { path: string; file: string }[] };

let el: HTMLElement;
let asked: string[];
let permission: string;

const trigger = () => el.querySelector<HTMLElement>('void-button[aria-label="More actions"]')!;
const items = () => [...el.querySelectorAll<HTMLElement>('void-dropdown-menu-item')];
const isOpen = () => trigger().getAttribute('aria-expanded') === 'true';
const key = (name: string) => document.activeElement!.dispatchEvent(new KeyboardEvent('keydown', { key: name, bubbles: true, cancelable: true, composed: true }));

async function open() {
  mount(el, { connected: true, route: '/starport/projects/prj_docs/installations/spi_wiki01' });
  await vi.waitFor(() => {
    expect(el.querySelector('void-tabs')).not.toBeNull();
    expect(trigger().getAttribute('aria-haspopup')).toBe('menu');
  });
}

beforeEach(() => {
  el = document.body.appendChild(document.createElement('div'));
  asked = [];
  permission = 'starport:admin';
  vi.stubGlobal('fetch', async (url: string) => {
    const path = url.split('?')[0]!;
    asked.push(path);
    if (path === '/api/v1/projects') return Response.json({ principal: 'user:ann', projects: [{ project_id: 'prj_docs', permissions: [permission], installation_grants: {} }] });
    const known = fixtures.find((f) => f.path === path);
    return known ? Response.json(files[`../public/mfe-verify/fixtures/${known.file}`]) : Response.json({}, { status: 404 });
  });
});

afterEach(() => {
  unmount(el);
  el.remove();
  vi.unstubAllGlobals();
});

describe('More actions', () => {
  it('trigger renders the 16x16 horizontal-dots SVG, hidden from assistive technology', async () => {
    await open();
    const svg = trigger().querySelector('svg')!;
    expect(Object.fromEntries([...svg.attributes].map((a) => [a.name, a.value]))).toMatchObject({ width: '16', height: '16', viewBox: '0 0 24 24', fill: 'currentColor', 'aria-hidden': 'true' });
    expect([...svg.querySelectorAll('circle')].map((c) => ['cx', 'cy', 'r'].map((a) => c.getAttribute(a)))).toEqual([['5', '12', '2'], ['12', '12', '2'], ['19', '12', '2']]);
    expect(trigger().textContent!.trim()).toBe('');
    expect(trigger().getAttribute('aria-label')).toBe('More actions');
  });

  it('opens with the keyboard, and reaches Uninstall last', async () => {
    await open();
    trigger().focus();
    key('Enter');
    await vi.waitFor(() => expect(document.activeElement).toBe(items()[0]));
    expect(isOpen()).toBe(true);
    expect(items().map((i) => i.textContent)).toEqual(['Refresh', 'Uninstall']);
    expect(items()[1]!.hasAttribute('destructive')).toBe(true);
    key('End');
    expect(document.activeElement).toBe(items()[1]);
    key('Enter');
    await vi.waitFor(() => expect(el.querySelector('void-dialog-title')?.textContent).toBe('Uninstall Team wiki?'));
    expect(isOpen()).toBe(false);
  });

  it('closes with Escape, and gives the focus back', async () => {
    await open();
    trigger().focus();
    key('ArrowDown');
    await vi.waitFor(() => expect(document.activeElement).toBe(items()[0]));
    key('Escape');
    await vi.waitFor(() => expect(isOpen()).toBe(false));
    expect(document.activeElement).toBe(trigger());
  });

  it('refreshes with a click', async () => {
    await open();
    trigger().click();
    await vi.waitFor(() => expect(isOpen()).toBe(true));
    const before = asked.length;
    items()[0]!.click();
    await vi.waitFor(() => expect(asked.slice(before)).toContain('/api/v1/projects/prj_docs/installations/spi_wiki01/status'));
    expect(isOpen()).toBe(false);
  });

  it('has no Uninstall for those who may not', async () => {
    permission = 'starport:write';
    await open();
    expect(items().map((i) => i.textContent)).toEqual(['Refresh']);
  });
});
