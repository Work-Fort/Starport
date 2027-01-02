// SPDX-License-Identifier: Apache-2.0
// The Void components aren't loaded here: their events are sent by hand. The
// answers are the fixtures of the verifier, unless a test says otherwise.
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { manifest, mount, unmount } from '../src/index';

const files = import.meta.glob<any>('../public/**/*.json', { eager: true, import: 'default' });
const read = (file: string) => files[`../public/${file}`];
const declared = read('mfe-verify.json') as { fixtures: { path: string; file: string }[] };
const fixture = (file: string) => read(`mfe-verify/fixtures/${file}.json`);

const WIKI = '/projects/prj_docs/installations/spi_wiki01';

interface Call {
  method: string;
  path: string;
  body: any;
}

let el: HTMLElement;
let calls: Call[];
/** What a test answers instead of a fixture. */
let instead: (call: Call) => unknown;

const settle = () => vi.advanceTimersByTimeAsync(50);
const text = () => el.textContent!.replace(/\s+/g, ' ');
const changes = () => calls.filter((c) => c.method !== 'GET');
const dialog = () => el.querySelector('void-dialog');
const send = (on: Element, type: string, detail?: unknown) => {
  on.dispatchEvent(new CustomEvent(type, { detail, bubbles: true, cancelable: true }));
  return settle();
};
const buttons = (name: string, within: Element = el) =>
  [...within.querySelectorAll('void-button')].filter((b) => (b.getAttribute('aria-label') ?? b.textContent!.trim()) === name);
const press = (name: string, within?: Element) => {
  const [found] = buttons(name, within);
  if (!found) throw new Error(`no button ${name} in ${text()}`);
  return send(found, 'void-click');
};
/** What the menu has, in order, with a line for a separator. */
const menu = () =>
  [...el.querySelectorAll('void-page-head void-dropdown-menu-content > *')].map((i) => (i.localName === 'void-dropdown-menu-separator' ? '-' : i.textContent!.trim()));
const choose = (name: string) => {
  const found = [...el.querySelectorAll('void-dropdown-menu-item')].find((i) => i.textContent!.trim() === name);
  if (!found) throw new Error(`no menu item ${name} in ${text()}`);
  return send(found, 'void-select', { value: '' });
};
const cards = () => [...el.querySelectorAll('void-card-grid > void-card')];
const card = (name: string) => cards().find((c) => c.querySelector('a')!.textContent === name)!;
/** The pairs of the description lists within, by their labels. */
const facts = (within: Element) => Object.fromEntries([...within.querySelectorAll('dl > div')].map((d) => [d.querySelector('dt')!.textContent, d.querySelector('dd')!.textContent!.replace(/\s+/g, ' ').trim()]));
const strip = () => Object.fromEntries([...el.querySelectorAll('void-figure')].map((f) => [f.querySelector('[data-void-type=label]')!.textContent, f.querySelector('[data-void-type=value]')!.textContent]));
/** A card of the overview. */
const part = (title: string) => [...el.querySelectorAll('void-card')].find((c) => c.querySelector('void-card-title')!.textContent!.trim() === title)!;
/** The wiki in trouble, in the middle of a rollout. */
const degraded = () => {
  const status = fixture('wiki-status');
  return {
    ...status,
    generation: '7',
    observed_generation: '6',
    lifecycle_state: 'INSTALLATION_LIFECYCLE_STATE_FAILED',
    current_operation_id: 'spo_9',
    components: [
      { ...status.components[0], health: 'COMPONENT_HEALTH_STOPPED', secrets_missing: true },
      { ...status.components[1], health: 'COMPONENT_HEALTH_UNHEALTHY', restarts: 14 },
    ],
    ingress: [{ ...status.ingress[0], protected_hop_verified: false }],
    pins: [{ ...status.pins[0], state: 'IMAGE_PIN_STATE_DRIFTED' }],
  };
};
const rollout = { operation_id: 'spo_9', kind: 'OPERATION_KIND_ROLLOUT', state: 'OPERATION_STATE_RUNNING', created_at: '2026-12-21T12:00:00Z' };
const troubled = ({ path }: Call) => (path === `${WIKI}/status` ? degraded() : path === `${WIKI}/operations/spo_9` ? rollout : undefined);
const submit = () => send(dialog()!.querySelector('form')!, 'submit');
const type = (value: string, within: Element = dialog()!) => send(within.querySelector('void-input')!, 'void-input', { value });
const go = (tab: string) => send(el.querySelector('void-tabs')!, 'void-change', { value: tab });

async function open(route = '') {
  mount(el, { fort: 'home', apiBase: '/forts/home/api/starport', connected: true, route: `/forts/home/starport${route}` });
  await settle();
}
/** Gives everyone these permissions on the project of the wiki. */
const as = (...permissions: string[]) => {
  instead = ({ path }) =>
    path === '/projects' ? { principal: 'user:ann', projects: [{ project_id: 'prj_docs', permissions, installation_grants: {} }] } : undefined;
};

beforeEach(() => {
  vi.useFakeTimers({ now: Date.parse('2026-12-21T12:00:00Z') });
  el = document.body.appendChild(document.createElement('div'));
  calls = [];
  instead = () => undefined;
  vi.stubGlobal('fetch', async (url: string, init: RequestInit) => {
    expect(url).toMatch(/^\/forts\/home\/api\/starport\/api\/v1\/projects/);
    expect(Object.keys(init.headers!)).not.toContain('Authorization');
    const full = url.replace('/forts/home/api/starport', '');
    const call = { method: init.method!, path: full.replace('/api/v1', ''), body: init.body ? JSON.parse(init.body as string) : undefined };
    calls.push(call);
    const own = instead(call);
    const known = declared.fixtures.find((f) => f.path === full.split('?')[0]);
    const got = own ?? (call.method === 'GET' && known ? read(`mfe-verify/fixtures/${known.file}`) : [404, { code: 'STARPORT_ERROR_CODE_NOT_FOUND', message: 'There is no such thing.' }]);
    const [status, body] = Array.isArray(got) ? got : [200, got];
    return new Response(JSON.stringify(body), { status });
  });
});

afterEach(() => {
  unmount(el);
  el.remove();
  vi.unstubAllGlobals();
  vi.useRealTimers();
  window.history.replaceState(null, '', '/');
});

describe('the module', () => {
  it('says the same as /ui/health', () => {
    expect(manifest).toEqual({ name: 'starport', label: 'Apps', route: '/starport', display: 'nav', icon: 'rocket' });
  });

  it('leaves nothing behind', async () => {
    await open(WIKI);
    unmount(el);
    const before = calls.length;
    await vi.advanceTimersByTimeAsync(120_000);
    expect(calls.length).toBe(before);
    expect(el.childElementCount).toBe(0);
    unmount(el); // harmless
  });

  it('keeps the address, and follows it', async () => {
    await open();
    el.querySelector<HTMLElement>('void-card-title a')!.click();
    await settle();
    expect(window.location.pathname).toMatch(/^\/forts\/home\/starport\/projects\/prj_(docs|web)\/installations\//);
    window.history.pushState(null, '', `/forts/home/starport${WIKI}?tab=jobs`);
    window.dispatchEvent(new PopStateEvent('popstate'));
    await settle();
    expect(text()).toContain('Migration');
    await go('revisions');
    expect(window.location.search).toBe('?tab=revisions');
    window.dispatchEvent(new CustomEvent('workfort:deep-link', { detail: { serviceRoute: '/other', path: '/starport' } }));
    await settle();
    expect(el.querySelector('void-tabs')).not.toBeNull();
    window.dispatchEvent(new CustomEvent('workfort:deep-link', { detail: { serviceRoute: '/starport', path: '/starport' } }));
    await settle();
    expect(el.querySelector('h1')!.textContent).toBe('Installations');
  });
});

describe('the installations', () => {
  it('are those of all projects', async () => {
    await open();
    const rows = cards().map((r) => r.textContent);
    expect(rows).toHaveLength(2);
    expect(rows[0]).toContain('Company blog');
    expect(rows[0]).toContain('Stopped');
    expect(rows[1]).toContain('Team wiki');
    expect(rows[1]).toContain('Running');
  });

  it('can be searched, and narrowed down to a project', async () => {
    await open();
    await type('wiki', el);
    expect(cards()).toHaveLength(1);
    await type('nothing like it', el);
    expect(text()).toContain('No matching installations');
    await type('', el);
    const select = el.querySelector('select')!;
    select.value = 'prj_web';
    select.dispatchEvent(new Event('change', { bubbles: true }));
    await settle();
    expect(cards()).toHaveLength(1);
    expect([...select.options].map((o) => o.value)).toEqual(['', 'prj_docs', 'prj_web']);
    await send(el.querySelector('void-switch')!, 'void-change', { checked: true });
    expect(calls.some((c) => c.path.startsWith('/projects/prj_web/') && c.path.includes('include_uninstalled=true'))).toBe(true);
  });

  it('show what is under way', async () => {
    instead = ({ path }) => (path.endsWith('spi_wiki01/status') ? { ...fixture('wiki-status'), current_operation_id: 'spo_9' } : undefined);
    await open();
    expect(text()).toContain('In progress');
  });

  it('are counted in the summary strip', async () => {
    await open();
    expect(strip()).toEqual({ Running: '1', 'Needs attention': '0', Deploying: '0', Databases: '1' });
    unmount(el);
    instead = troubled;
    await open();
    expect(strip()).toEqual({ Running: '0', 'Needs attention': '1', Deploying: '1', Databases: '1' });
    await type('blog', el);
    expect(cards()).toHaveLength(1);
    expect(strip()).toEqual({ Running: '0', 'Needs attention': '0', Deploying: '0', Databases: '0' });
  });

  it('say on their cards where they are and how, without generations', async () => {
    await open();
    expect(facts(card('Team wiki'))).toEqual({ Routing: 'wiki.example.comPrivate', Components: '2 of 2 healthy1 restart', Database: 'PostgreSQL 17 · 20 GiB' });
    expect(facts(card('Company blog'))).toEqual({ Routing: 'No routes', Components: 'No components', Database: 'No database' });
    expect(text()).not.toContain('Generation');
    expect(el.querySelector('void-progress')).toBeNull();
    unmount(el);
    instead = troubled;
    await open();
    const wiki = card('Team wiki');
    expect(facts(wiki).Components).toBe('0 of 2 healthyUnhealthyMissing secrets14 restarts');
    expect(wiki.textContent).toContain('In progressRollout');
    expect(wiki.querySelector('void-progress')!.hasAttribute('indeterminate')).toBe(true);
  });

  /** The wiki, running, with this about its second component. */
  const running = (worker: object, more: object = {}) => {
    const status = fixture('wiki-status');
    instead = ({ path }) => (path === `${WIKI}/status` ? { ...status, components: [{ ...status.components[0], restarts: 0 }, { ...status.components[1], restarts: 0, ...worker }], ...more } : undefined);
    return open();
  };
  const head = (name: string) => {
    const state = card(name).querySelector('void-card-header > void-state')!;
    return [state.textContent!.trim(), state.getAttribute('color')];
  };

  it('say in the card header that a running app needs attention', async () => {
    await running({});
    expect(head('Team wiki')).toEqual(['Running', 'success']);
    unmount(el);
    await running({ health: 'COMPONENT_HEALTH_UNHEALTHY' });
    expect(head('Team wiki')).toEqual(['Needs attention', 'error']);
    expect(strip()['Needs attention']).toBe('1');
    unmount(el);
    // Only a warning: the hop to the app isn't verified.
    await running({}, { ingress: [{ ...fixture('wiki-status').ingress[0], protected_hop_verified: false }] });
    expect(head('Team wiki')).toEqual(['Needs attention', 'warning']);
    unmount(el);
    // Another state than running says enough by itself.
    instead = troubled;
    await open();
    expect(head('Team wiki')).toEqual(['Failed', 'error']);
  });

  it('say on the card itself why a running app needs attention', async () => {
    const [route] = fixture('wiki-status').ingress;
    const [pin] = fixture('wiki-status').pins;
    const unverified = { ...route, protected_hop_verified: false };
    // An unverified hop, on the line of its route.
    await running({}, { ingress: [unverified] });
    expect(head('Team wiki')).toEqual(['Needs attention', 'warning']);
    expect(facts(card('Team wiki'))).toEqual({ Routing: 'wiki.example.comPrivateNot verified', Components: '2 of 2 healthy', Database: 'PostgreSQL 17 · 20 GiB' });
    unmount(el);
    // It is never among the routes that a card has no room for.
    await running({}, { ingress: [{ ...route, host: 'a.example.com' }, { ...route, host: 'b.example.com' }, unverified] });
    expect(facts(card('Team wiki')).Routing).toBe('wiki.example.comPrivateNot verifieda.example.comPrivate+1');
    unmount(el);
    // A pin that drifted, on a line that is only there for it.
    await running({}, { pins: [{ ...pin, name: 'web', state: 'IMAGE_PIN_STATE_DRIFTED' }, { ...pin, name: 'worker' }] });
    expect(head('Team wiki')).toEqual(['Needs attention', 'error']);
    expect(facts(card('Team wiki'))).toMatchObject({ Routing: 'wiki.example.comPrivate', 'Image pins': 'webDrifted' });
    unmount(el);
    await running({}, { database: { ...fixture('wiki-status').database, state: 'DATABASE_STATE_FAILED' } });
    expect(head('Team wiki')).toEqual(['Needs attention', 'error']);
    expect(facts(card('Team wiki')).Database).toBe('PostgreSQL 17 · 20 GiBFailed');
  });

  it('are counted as Running in the summary strip only when they do not need attention', async () => {
    await running({});
    expect(strip()).toMatchObject({ Running: '1', 'Needs attention': '0' });
    unmount(el);
    await running({ health: 'COMPONENT_HEALTH_UNHEALTHY' });
    expect(head('Team wiki')[0]).toBe('Needs attention');
    expect(strip()).toMatchObject({ Running: '0', 'Needs attention': '1' });
  });

  it('have the same state at the top of their page as on their card', async () => {
    await running({ health: 'COMPONENT_HEALTH_UNHEALTHY' });
    const onCard = head('Team wiki');
    unmount(el);
    await open(WIKI);
    const top = el.querySelector('void-page-head')!;
    const state = top.querySelector('dd void-state')!;
    expect([state.textContent!.trim(), state.getAttribute('color')]).toEqual(onCard);
    expect(onCard).toEqual(['Needs attention', 'error']);
    expect(facts(top)).not.toHaveProperty('Desired state');
  });

  it.each([
    [1, '1 restart', false],
    [2, '2 restarts', false],
    [3, '3 restarts', true],
  ])('and the overview show %i restarts as a warning only from 3 on', async (n, label, warns) => {
    const warnings = (within: Element) => [...within.querySelectorAll('void-state[color=warning]')].map((s) => s.textContent!.trim());
    await running({ restarts: n });
    expect(facts(card('Team wiki')).Components).toBe(`2 of 2 healthy${label}`);
    expect(warnings(card('Team wiki'))).toEqual(warns ? [label] : []);
    expect(head('Team wiki')).toEqual(['Running', 'success']);
    unmount(el);
    await open(WIKI);
    const shown = [...part('Components').querySelectorAll('dl > div')].filter((d) => d.querySelector('dt')!.textContent === 'Restarts');
    expect(shown.map((d) => d.querySelector('dd')!.textContent)).toEqual(['0', String(n)]);
    expect(warnings(part('Components'))).toEqual(warns ? [String(n)] : []);
  });

  it('follow only what is under way, until it ends', async () => {
    let busy = true;
    instead = (call) => (busy ? troubled(call) : undefined);
    await open();
    const before = calls.length;
    busy = false;
    await vi.advanceTimersByTimeAsync(5_100);
    expect(calls.slice(before).map((c) => c.path)).toEqual([`${WIKI}/status`]);
    expect(text()).not.toContain('In progress');
    expect(strip().Deploying).toBe('0');
    await vi.advanceTimersByTimeAsync(20_000);
    expect(calls.length).toBe(before + 1);
  });

  it('say when a status is missing', async () => {
    instead = ({ path }) => (path === `${WIKI}/status` ? [503, {}] : undefined);
    await open();
    expect(text()).toContain('Apps is unreachable');
    expect(card('Team wiki').textContent).toContain('Running');
    instead = () => undefined;
    await press('Try again');
    expect(text()).not.toContain('Apps is unreachable');
    expect(facts(card('Team wiki')).Components).toContain('2 of 2 healthy');
  });

  it('say why there are none', async () => {
    instead = ({ path }) => (path === '/projects' ? { principal: 'user:ann', projects: [] } : undefined);
    await open();
    expect(el.querySelector('void-empty')!.textContent).toBe('No projectsAsk an administrator for access.');
    unmount(el);
    instead = () => [401, { code: 'STARPORT_ERROR_CODE_UNAUTHENTICATED', message: 'Sign in with a valid token.' }];
    await open();
    expect(text()).toContain('Not signed in');
    instead = () => undefined;
    await press('Try again');
    expect(text()).toContain('Team wiki');
  });

  it('are shown without a project that gives no answer', async () => {
    instead = ({ path }) => (path.startsWith('/projects/prj_web/') ? [503, {}] : undefined);
    await open();
    expect(text()).toContain("Some projects can't be shown");
    expect(text()).toContain('Team wiki');
  });
});

describe('an installation', () => {
  it('shows its parts', async () => {
    await open(WIKI);
    for (const want of ['Team wiki', '3 / 3', 'Healthy', 'wiki.example.com', 'Verified', 'wiki.apps.example.com (internal CA)', 'repo_postgres', 'Rollback']) expect(text()).toContain(want);
    await go('operations');
    expect(text()).toContain("A component didn't become ready in time.");
    await go('jobs');
    expect(text()).toContain('migrate');
    await go('database');
    for (const want of ['20 GiB', 'drv_wiki_data_1', 'drv_wiki_data_2', 'v2', '700 MiB']) expect(text()).toContain(want);
    expect(text()).toMatch(/Last verified restore.*Dec 18, 2026/);
  });

  it('has cards for routing, components and the database, and keeps the rest closed', async () => {
    await open(WIKI);
    expect(facts(part('Routing'))).toMatchObject({ Visibility: 'Private', Target: 'web:http' });
    expect(facts(part('Components'))).toMatchObject({ Health: 'Healthy', Secrets: 'OK' });
    expect(facts(part('Database'))).toMatchObject({ Version: 'PostgreSQL 17', Storage: '20 GiB' });
    const details = el.querySelector('void-collapsible')!;
    expect(details.hasAttribute('open')).toBe(false);
    expect(details.querySelector('void-collapsible-trigger')!.textContent).toBe('Technical details');
    const closed = details.querySelector('void-collapsible-content')!;
    for (const only of ['Image pins', 'Generation (observed / desired)', 'sha256:']) {
      expect(closed.textContent).toContain(only);
      expect(text().split(only).length, only).toBe(closed.textContent!.split(only).length);
    }
    await press('Manage database');
    expect(window.location.search).toBe('?tab=database');
  });

  it('shows the desired state only when it differs', async () => {
    await open(WIKI);
    expect(facts(el.querySelector('void-page-head')!)).toMatchObject({ State: 'Running', 'Active revision': 'spr_wiki0002' });
    expect(text()).not.toContain('Desired state');
    expect(text()).not.toContain('Needs attention');
    unmount(el);
    instead = troubled;
    await open(WIKI);
    expect(facts(el.querySelector('void-page-head')!)).toMatchObject({ State: 'Failed', 'Desired state': 'Running' });
  });

  it('says what needs attention', async () => {
    instead = troubled;
    await open(WIKI);
    const states = (d: Element) => [...d.querySelectorAll('void-state')].map((s) => s.textContent!.trim());
    const found = [...part('Needs attention').querySelectorAll('dl > div')].map((d) => [d.querySelector('dt')!.textContent, d.querySelector('strong')!.textContent, ...states(d)]);
    // The state is in the head of the page.
    expect(found).toEqual([
      ['Components', 'web', 'Missing secrets'],
      ['Components', 'worker', 'Unhealthy', '14 restarts'],
      ['Upstream TLS', 'wiki.example.com', 'Not verified'],
      ['Image pins', 'web', 'Drifted'],
    ]);
    expect(part('Needs attention').querySelector('void-card-title void-state')!.getAttribute('color')).toBe('error');
    // It is a card like the others, and the first of them: not a box of text.
    expect(part('Needs attention')).toBe(el.querySelector('void-card'));
    expect([...el.querySelectorAll('void-alert')].map((a) => a.querySelector('void-alert-title')!.textContent)).toEqual(['Rollout: running']);
    expect(text()).toContain('Rollout: running');
  });

  it('puts the same space between the cards of the overview both ways', async () => {
    await open(WIKI);
    const split = part('Database').parentElement!;
    expect(split.localName).toBe('void-split');
    // The space of a split is that of a group, unless it is set to that of the stack.
    expect(split.style.getPropertyValue('--void-gap-group')).toBe('var(--void-gap-stack)');
    for (const stack of [split.parentElement!, part('Routing').parentElement!]) expect(stack.getAttribute('gap')).toBe('stack');
    expect(part('Components').parentElement).toBe(part('Routing').parentElement);
  });

  it('may have no routes, components or database', async () => {
    await open('/projects/prj_web/installations/spi_blog01');
    expect(text()).toContain('No routes configured');
    expect(text()).toContain('No components');
    expect(part('Database')).toBeUndefined();
  });

  it('offers only what the caller may do', async () => {
    const offered = async (tab: string) => {
      await go(tab);
      return [...el.querySelectorAll('void-button')].map((b) => b.getAttribute('aria-label') === 'More actions' ? 'More actions' : b.textContent!.trim());
    };
    as('starport:read');
    await open(WIKI);
    for (const tab of ['revisions', 'database']) expect(await offered(tab)).toEqual(['More actions']);
    expect(menu()).toEqual(['Refresh']);
    unmount(el);
    as('starport:write');
    await open(WIKI);
    expect(await offered('revisions')).toEqual(['Stop', 'More actions', 'Deploy revision', 'Roll back']);
    expect(await offered('database')).toEqual(['Stop', 'More actions', 'Create backup']);
    expect(menu()).toEqual(['Refresh']);
    unmount(el);
    as('starport:admin');
    await open(WIKI);
    expect(await offered('database')).toEqual(['Stop', 'More actions', 'Rotate credentials', 'Create backup', 'Restore', 'Restore']);
    expect(menu()).toEqual(['Refresh', '-', 'Uninstall']);
  });

  it('is stopped once that is confirmed, and followed until then', async () => {
    let state = 'RUNNING';
    let busy = false;
    const operation = () => ({ operation_id: 'spo_9', kind: 'OPERATION_KIND_STOP', state: `OPERATION_STATE_${state}`, created_at: '2026-12-21T12:00:00Z', finished_at: '2026-12-21T12:01:00Z' });
    instead = ({ method, path }) => {
      if (method === 'POST') {
        busy = true;
        return [202, operation()];
      }
      if (path.endsWith('/status')) return { ...fixture('wiki-status'), ...(busy ? { current_operation_id: 'spo_9' } : {}) };
      if (path.endsWith('/operations/spo_9')) return operation();
      return undefined;
    };
    await open(WIKI);
    await press('Stop');
    expect(dialog()!.querySelector('void-dialog-title')!.textContent).toBe('Stop Team wiki?');
    expect(dialog()!.querySelector('p')!.textContent).toBe('Traffic stops until you start it again.');
    expect(changes()).toEqual([]);
    await submit();
    expect(dialog()).toBeNull();
    expect(changes()).toEqual([{ method: 'POST', path: `${WIKI}/stop`, body: { idempotency_key: expect.stringMatching(/^[0-9a-f-]{36}$/), expected_generation: '3' } }]);
    expect(text()).toContain('Stop: running');
    const before = calls.length;
    await vi.advanceTimersByTimeAsync(3_100);
    expect(calls.length).toBeGreaterThan(before);
    busy = false;
    state = 'SUCCEEDED';
    await vi.advanceTimersByTimeAsync(3_100);
    expect(text()).toContain('Stop: succeeded');
    expect(el.querySelector('void-progress')).toBeNull();
    const after = calls.length;
    await vi.advanceTimersByTimeAsync(10_000);
    expect(calls.length).toBe(after); // it isn't in a hurry any more
  });

  it('is only uninstalled when its slug is typed', async () => {
    instead = ({ method }) => (method === 'POST' ? [202, { operation_id: 'spo_9' }] : undefined);
    await open(WIKI);
    await choose('Uninstall');
    expect(dialog()!.querySelector('void-dialog-title')!.textContent).toBe('Uninstall Team wiki?');
    expect(dialog()!.querySelector('p')!.textContent).toBe('This removes the app. Its database is kept.');
    expect(dialog()!.querySelector('void-field')!.getAttribute('label')).toBe('Type wiki to confirm');
    await type('wik');
    await submit();
    expect(changes()).toEqual([]);
    await type('wiki');
    await submit();
    expect(changes().map((c) => c.path)).toEqual([`${WIKI}/uninstall`]);
  });

  it('keeps a dialog open that was refused, and repeats it with the same key', async () => {
    let refusal: unknown = [409, { code: 'STARPORT_ERROR_CODE_OPERATION_IN_PROGRESS', message: 'x', operation_id: 'spo_1' }];
    instead = ({ method }) => (method === 'POST' ? refusal : undefined);
    await open(`${WIKI}?tab=revisions`);
    await press('Roll back to revision 1');
    await submit();
    expect(dialog()!.textContent).toContain('still running');
    refusal = [202, { operation_id: 'spo_2' }];
    await submit();
    expect(dialog()).toBeNull();
    const [first, second] = changes();
    expect(first!.body).toMatchObject({ revision_id: 'spr_wiki0001', expected_generation: '3' });
    expect(second!.body).toEqual(first!.body);
  });

  it('has a database that can be backed up, restored and given a new password', async () => {
    instead = ({ method }) => (method === 'POST' ? [202, { operation_id: 'spo_9' }] : undefined);
    await open(`${WIKI}?tab=database`);
    await press('Create backup');
    await submit();
    await press('Restore spb_wiki0001');
    expect(dialog()!.querySelector('p')!.textContent).toMatch(/^The database returns to .*2026.*\. The current drive is kept\.$/);
    expect(dialog()!.querySelector('void-field > void-field-helper')!.textContent).toBe('Use lowercase letters, numbers, and hyphens.');
    await type('Not A Name');
    await submit();
    await type('data-3');
    await submit();
    await press('Rotate credentials');
    expect(dialog()!.querySelector('void-dialog-title')!.textContent).toBe('Rotate database credentials');
    expect(dialog()!.querySelector('p')!.textContent).toBe('The database restarts, then the app connects with the new password.');
    expect(dialog()!.querySelector('void-field > void-field-helper')!.textContent).toBe('Now: v2');
    await type('v2'); // the present one
    await submit();
    await type('v3');
    await submit();
    expect(changes().map(({ path, body: { idempotency_key: _, ...body } }) => [path, body])).toEqual([
      [`${WIKI}/database/backups`, { expected_generation: '3' }],
      [`${WIKI}/database/restore`, { expected_generation: '3', backup_id: 'spb_wiki0001', target_name: 'data-3' }],
      [`${WIKI}/database/rotate-credentials`, { expected_generation: '3', credential_version: 'v3' }],
    ]);
  });

  it('turns the pages of a list', async () => {
    instead = ({ path }) => {
      if (!path.startsWith(`${WIKI}/operations?`)) return undefined;
      return path.includes('page_token=t2') ? { operations: [] } : { ...fixture('wiki-operations'), next_page_token: 't2' };
    };
    await open(`${WIKI}?tab=operations`);
    await send(el.querySelector('void-pagination')!, 'void-change', { value: 2 });
    expect(text()).toContain('No operations');
    await send(el.querySelector('void-pagination')!, 'void-change', { value: 1 });
    expect(text()).toContain('Database restore');
  });

  it('reads everything again from the menu', async () => {
    await open(WIKI);
    const before = calls.length;
    await choose('Refresh');
    expect(calls.slice(before).map((c) => c.path)).toContain(`${WIKI}/status`);
  });

  it('may not be there', async () => {
    await open('/projects/prj_docs/installations/spi_none');
    expect(text()).toContain('Not found');
    expect(buttons('Stop')).toEqual([]);
  });
});

/** Types into the field with this label. */
const fill = (label: string, value: string) => {
  const field = dialog()!.querySelector(`void-field[label="${label}"]`)!;
  return send(field.querySelector('void-input, void-textarea')!, 'void-input', { value });
};
const field = (label: string) => dialog()!.querySelector(`void-field[label="${label}"]`)!;
const helper = (label: string) => field(label).querySelector('void-field-helper')!.textContent;
const confirm = () => dialog()!.querySelector<HTMLElement & { disabled: boolean }>('void-button[type="submit"]')!;
const UUID = /^[0-9a-f-]{36}$/;
const IMAGE = { factory_repository_id: 'repo_wiki', digest: `sha256:${'c'.repeat(64)}` };
const RELEASE = { components: [{ name: 'web', role: 'COMPONENT_ROLE_FRONT', image: IMAGE }] };
const JOB = { name: 'seed', image: IMAGE, max_duration_sec: 60 };
/** Gives these permissions on the project of the wiki, and accepts every change. */
const accepting = (...permissions: string[]) => {
  as(...permissions);
  const access = instead;
  instead = (call) => (call.method === 'POST' ? [202, { operation_id: 'spo_9' }] : access(call));
};

describe('New installation', () => {
  it('creates one from a release', async () => {
    accepting('starport:write');
    await open();
    await press('New installation');
    expect(dialog()!.querySelector('void-dialog-title')!.textContent).toBe('New installation');
    expect([...dialog()!.querySelectorAll('void-field')].map((f) => f.getAttribute('label'))).toEqual(['Project', 'Slug', 'Display name', 'Release spec (JSON)']);
    expect(helper('Release spec (JSON)')).toBe('Paste an app release specification.');
    expect(confirm().textContent).toBe('Create');
    await fill('Slug', 'notes');
    await fill('Release spec (JSON)', JSON.stringify(RELEASE));
    expect(confirm().disabled).toBe(true); // it has no name yet
    await fill('Display name', 'Team notes');
    const before = calls.length;
    await submit();
    expect(dialog()).toBeNull();
    expect(changes()).toEqual([
      { method: 'POST', path: '/projects/prj_docs/installations', body: { idempotency_key: expect.stringMatching(UUID), slug: 'notes', display_name: 'Team notes', release: RELEASE } },
    ]);
    expect(calls.slice(before).some((c) => c.method === 'GET' && c.path.startsWith('/projects/prj_docs/installations?'))).toBe(true);
  });

  it('is offered for the projects that the caller may write to', async () => {
    const project = (project_id: string, permissions: string[], installation_grants = {}) => ({ project_id, permissions, installation_grants });
    let projects = [project('prj_docs', ['starport:read'], { spi_wiki01: ['starport:admin'] }), project('prj_web', ['starport:run_job'])];
    instead = ({ path }) => (path === '/projects' ? { principal: 'user:ann', projects } : undefined);
    await open();
    expect(text()).toContain('Team wiki');
    expect(buttons('New installation')).toEqual([]);
    unmount(el);
    projects = [project('prj_docs', ['starport:read']), project('prj_new', ['starport:write']), project('prj_web', ['starport:admin'])];
    await open();
    await press('New installation');
    expect([...dialog()!.querySelectorAll('option')].map((o) => o.value)).toEqual(['prj_new', 'prj_web']);
  });

  it('says which part of the release is refused, and repeats it with the same key', async () => {
    accepting('starport:write');
    const accept = instead;
    let refused = true;
    instead = (call) =>
      call.method === 'POST' && refused ? [400, { code: 'STARPORT_ERROR_CODE_INVALID_ARGUMENT', message: 'want a digest', field: 'release.components[0].image' }] : accept(call);
    await open();
    await press('New installation');
    await fill('Slug', 'notes');
    await fill('Display name', 'Team notes');
    await fill('Release spec (JSON)', JSON.stringify(RELEASE));
    await submit();
    expect(dialog()!.querySelector('void-alert')!.textContent).toContain('release.components[0].image: want a digest');
    refused = false;
    await submit();
    expect(dialog()).toBeNull();
    const [first, second] = changes();
    expect(second!.body).toEqual(first!.body);
  });
});

describe('Deploy revision', () => {
  it('rolls a release out from the generation that is shown', async () => {
    accepting('starport:write');
    await open(`${WIKI}?tab=revisions`);
    await press('Deploy revision');
    expect(dialog()!.querySelector('void-dialog-title')!.textContent).toBe('Deploy revision');
    expect(helper('Release spec (JSON)')).toBe('Starts a rolling update for this installation.');
    expect(confirm().textContent).toBe('Deploy');
    await fill('Release spec (JSON)', JSON.stringify(RELEASE, null, 2));
    await submit();
    expect(dialog()).toBeNull();
    expect(changes()).toEqual([{ method: 'POST', path: `${WIKI}/rollouts`, body: { idempotency_key: expect.stringMatching(UUID), expected_generation: '3', release: RELEASE } }]);
  });

  it('takes the request of the API too, but not its key or generation', async () => {
    accepting('starport:write');
    await open(`${WIKI}?tab=revisions`);
    await press('Deploy revision');
    await fill('Release spec (JSON)', JSON.stringify({ idempotency_key: 'old', expected_generation: '1', release: RELEASE }));
    await submit();
    expect(changes().map((c) => c.body)).toEqual([{ idempotency_key: expect.stringMatching(UUID), expected_generation: '3', release: RELEASE }]);
  });
});

describe('Run job', () => {
  const MAINTENANCE = 'ONE_SHOT_JOB_PURPOSE_AD_HOC_MAINTENANCE';
  const BOOTSTRAP = 'ONE_SHOT_JOB_PURPOSE_AD_HOC_BOOTSTRAP';
  const choosePurpose = (label: string) => {
    const select = field('Purpose').querySelector('select')!;
    select.value = [...select.options].find((o) => o.textContent === label)!.value;
    select.dispatchEvent(new Event('change', { bubbles: true }));
    return settle();
  };

  it('runs a job once, for maintenance unless something else is chosen', async () => {
    accepting('starport:read', 'starport:run_job');
    await open(`${WIKI}?tab=jobs`);
    await press('Run job');
    expect(dialog()!.querySelector('void-dialog-title')!.textContent).toBe('Run one-shot job');
    expect([...dialog()!.querySelectorAll('void-field')].map((f) => f.getAttribute('label'))).toEqual(['Purpose', 'Job spec (JSON)']);
    expect([...field('Purpose').querySelectorAll('option')].map((o) => o.textContent)).toEqual(['Maintenance', 'Bootstrap']);
    expect(helper('Job spec (JSON)')).toBe("Runs once using this installation's configuration.");
    expect(confirm().textContent).toBe('Run job');
    await fill('Job spec (JSON)', JSON.stringify(JOB));
    await submit();
    expect(dialog()).toBeNull();
    await press('Run job');
    await choosePurpose('Bootstrap');
    await fill('Job spec (JSON)', JSON.stringify(JOB));
    await submit();
    const sent = (purpose: string) => ({ method: 'POST', path: `${WIKI}/jobs`, body: { idempotency_key: expect.stringMatching(UUID), expected_generation: '3', purpose, job: JOB } });
    expect(changes()).toEqual([sent(MAINTENANCE), sent(BOOTSTRAP)]);
  });

  it('takes the purpose of the JSON over the one that is chosen', async () => {
    accepting('starport:read', 'starport:run_job');
    await open(`${WIKI}?tab=jobs`);
    await press('Run job');
    await fill('Job spec (JSON)', JSON.stringify({ purpose: BOOTSTRAP, job: JOB }));
    await submit();
    expect(changes().map((c) => c.body)).toEqual([expect.objectContaining({ purpose: BOOTSTRAP, job: JOB })]);
  });

  it('has another key for another purpose', async () => {
    as('starport:read', 'starport:run_job');
    const access = instead;
    instead = (call) => (call.method === 'POST' ? [503, {}] : access(call));
    await open(`${WIKI}?tab=jobs`);
    await press('Run job');
    await fill('Job spec (JSON)', JSON.stringify(JOB));
    await submit();
    await submit();
    await choosePurpose('Bootstrap');
    await submit();
    const [first, again, other] = changes().map((c) => c.body.idempotency_key);
    expect(again).toBe(first);
    expect(other).not.toBe(first);
  });
});

describe('the changes that take JSON', () => {
  const PLACES = [
    ['New installation', '', 'Release spec (JSON)'],
    ['Deploy revision', `${WIKI}?tab=revisions`, 'Release spec (JSON)'],
    ['Run job', `${WIKI}?tab=jobs`, 'Job spec (JSON)'],
  ] as const;

  it.each(PLACES)('%s is not offered to those who may only read', async (name, route) => {
    as('starport:read');
    await open(route);
    expect(text()).toContain('Team wiki');
    expect(buttons(name)).toEqual([]);
  });

  it.each(PLACES)('%s refuses what is not JSON', async (name, route, label) => {
    accepting('starport:write', 'starport:run_job');
    await open(route);
    await press(name);
    if (name === 'New installation') {
      await fill('Slug', 'notes');
      await fill('Display name', 'Team notes');
    }
    expect(field(label).hasAttribute('error')).toBe(false);
    expect(confirm().disabled).toBe(true);
    await fill(label, '{"components": [');
    expect(field(label).getAttribute('error')).toBe('Enter valid JSON.');
    await submit();
    expect(changes()).toEqual([]);
    await fill(label, '{}');
    expect(field(label).hasAttribute('error')).toBe(false);
    expect(confirm().disabled).toBe(false);
    await fill(label, '{"componentz": []}'); // JSON, but with a typo
    await submit();
    expect(changes()).toEqual([]);
    expect(dialog()!.querySelector('void-alert')!.textContent).toContain('componentz');
  });

  it('Run job needs the permission to run jobs, which admin does not include', async () => {
    as('starport:admin');
    await open(`${WIKI}?tab=jobs`);
    expect(text()).toContain('migrate');
    expect(buttons('Run job')).toEqual([]);
  });

  it('are not offered while the installation is uninstalled', async () => {
    as('starport:admin', 'starport:run_job');
    const access = instead;
    instead = (call) => (call.path === WIKI ? { ...fixture('wiki'), uninstall_requested: true } : access(call));
    await open(`${WIKI}?tab=revisions`);
    expect(text()).toContain('spr_wiki0002');
    expect(buttons('Deploy revision')).toEqual([]);
    await go('jobs');
    expect(text()).toContain('migrate');
    expect(buttons('Run job')).toEqual([]);
  });
});

describe('the details of a revision', () => {
  it('are closed at first, and have the release as JSON', async () => {
    as('starport:read');
    await open(`${WIKI}?tab=revisions`);
    const all = [...el.querySelectorAll('void-collapsible')];
    expect(all).toHaveLength(2);
    for (const c of all) {
      expect(c.hasAttribute('open')).toBe(false);
      expect(c.querySelector('void-collapsible-trigger')!.textContent).toBe('Show details');
    }
    const code = all[0]!.querySelector('void-collapsible-content void-code[language="json"] > pre > code')!.textContent!;
    const { components } = fixture('wiki-revisions').revisions[0];
    expect(JSON.parse(code)).toEqual({ components });
    expect(code).toBe(JSON.stringify(JSON.parse(code), null, 2));
  });
});

describe('the layout', () => {
  it('uses the full width of the page', async () => {
    for (const route of ['', WIKI]) {
      await open(route);
      expect(el.querySelector('void-page')!.getAttribute('width'), route || '/').toBe('full');
      unmount(el);
    }
  });

  /** What people can operate in a row. A closed menu counts as its button. */
  const inline = (row: Element) =>
    [...row.querySelectorAll('void-button, void-switch, void-input, void-select, void-dropdown-menu-item, a')].filter((c) => !c.closest('void-dropdown-menu-content'));
  const ROWS = 'void-actions, void-toolbar, void-page-head, void-section-head, void-dialog-actions, void-alert-actions, void-card, tbody tr';

  it('never puts more than 4 controls in a row', async () => {
    as('starport:admin', 'starport:run_job');
    const seen = new Set<string>();
    for (const route of ['', ...['overview', 'revisions', 'operations', 'database', 'jobs'].map((t) => `${WIKI}?tab=${t}`)]) {
      await open(route);
      for (const row of el.querySelectorAll(ROWS)) {
        seen.add(row.localName);
        expect(inline(row).length, `${row.localName} at ${route || '/'}`).toBeLessThanOrEqual(4);
      }
      unmount(el);
    }
    expect([...seen]).toEqual(expect.arrayContaining(['void-actions', 'void-toolbar', 'void-page-head', 'void-section-head', 'void-card', 'tr']));
  });

  it('keeps the filters to a project, a search and a switch', async () => {
    await open();
    expect(inline(el.querySelector('void-toolbar')!).map((c) => c.localName)).toEqual(['void-select', 'void-input', 'void-switch']);
    // Its label is beside the switch, not above it.
    expect(el.querySelector('void-switch')!.textContent!.trim()).toBe('Include uninstalled');
    expect(el.querySelector('void-switch')!.closest('void-field')).toBeNull();
  });
});

describe('the errors', () => {
  it.each([
    [401, 'Not signed in'],
    [403, 'Access denied'],
    [404, 'Not found'],
    [400, 'Something went wrong'],
    [503, 'Apps is unreachable'],
  ])('with status %i are titled %s', async (status, title) => {
    instead = () => [status, {}];
    await open();
    expect(el.querySelector('void-alert-title')!.textContent).toBe(title);
    expect(buttons('Try again')).toHaveLength(1);
  });
});

describe('security advisories', () => {
  const advisory = (id: string, severity: string, more: object = {}) => ({
    advisory_id: id, advisory_version: 1, status: 'ADVISORY_STATUS_ACTIVE', entry_kind: 'CATALOG_ENTRY_KIND_CONTAINER_APP', entry_id: 'wiki',
    severity: `SECURITY_SCAN_SEVERITY_${severity}`, summary: `${id} needs an update.`, published_at: '2026-12-20T09:00:00Z', updated_at: '2026-12-20T09:00:00Z', ...more,
  });
  const advise = (...advisories: object[]) => {
    instead = ({ path }) => (path === `${WIKI}/advisories` ? { schema_version: 1, generated_at: '2026-12-21T11:45:00Z', advisories } : undefined);
  };
  const LOOK = 'Nothing was removed, please take a look.';
  const TITLE = 'A serious problem was found in this version';
  const head = () => facts(el.querySelector('void-page-head')!);

  it('are on the card of an installation, which still says how it runs', async () => {
    advise(advisory('CVE-1', 'CRITICAL'));
    await open();
    const states = [...card('Team wiki').querySelectorAll('void-state')].map((s) => [s.textContent!.trim(), s.getAttribute('color')]);
    expect(states[0]).toEqual(['Running', 'success']);
    expect(states[1]).toEqual(['Problem found', 'error']);
    expect(card('Team wiki').textContent).toContain(LOOK);
    expect(cards().filter((c) => c.textContent!.includes(LOOK))).toHaveLength(1);
  });

  it('count toward what needs attention only if one is serious', async () => {
    advise(advisory('CVE-1', 'CRITICAL'), advisory('CVE-2', 'LOW'));
    await open();
    // The advisory didn't stop it: it still runs.
    expect(strip()).toMatchObject({ Running: '1', 'Needs attention': '1' });
    await type('blog', el);
    expect(strip()).toMatchObject({ Running: '0', 'Needs attention': '0' });
    unmount(el);
    // Something else that is wrong doesn't count it twice.
    instead = (call) => (call.path === `${WIKI}/advisories` ? { schema_version: 1, generated_at: '2026-12-21T11:45:00Z', advisories: [advisory('CVE-1', 'HIGH')] } : troubled(call));
    await open();
    expect(strip()).toMatchObject({ Running: '0', 'Needs attention': '1' });
    unmount(el);
    advise(advisory('CVE-1', 'MEDIUM'), advisory('CVE-2', 'LOW'), advisory('CVE-3', 'INFO'));
    await open();
    expect(strip()).toMatchObject({ Running: '1', 'Needs attention': '0' });
  });

  it('are on the page of an installation, with what was found', async () => {
    advise(advisory('CVE-1', 'CRITICAL', { fixed_version: '1.2.1' }), advisory('CVE-2', 'MEDIUM'));
    await open(WIKI);
    const notice = [...el.querySelectorAll('void-alert')].find((a) => a.querySelector('void-alert-title')!.textContent === TITLE)!;
    expect(notice.getAttribute('color')).toBe('error');
    expect(notice.querySelector('void-alert-description')!.textContent).toBe(
      "It is in your Fort. Nothing was removed or turned off there, so please take a look. New people can't install it until the problem is fixed.",
    );
    expect(head()).toMatchObject({ State: 'Running', 'Security check': 'Problem found', Checked: expect.stringContaining('2026') });
    const found = part('What the security check found');
    expect([...found.querySelectorAll('void-state')].map((s) => [s.textContent!.trim(), s.getAttribute('color')])).toEqual([['Serious', 'error'], ['Small', 'warning']]);
    expect(found.textContent).toContain('CVE-2 needs an update.');
    expect(found.textContent!.split('Update to 1.2.1.')).toHaveLength(2);
    expect(found.textContent!.split('Update to')).toHaveLength(2); // only where there is a fix
    expect(buttons('Stop')).toHaveLength(1); // nothing else changed
    expect(changes()).toEqual([]);
  });

  it('are only notes if all are small', async () => {
    advise(advisory('CVE-1', 'MEDIUM', { fixed_version: '1.2.1' }), advisory('CVE-2', 'LOW'), advisory('CVE-3', 'INFO'));
    await open(WIKI);
    expect(head()).toMatchObject({ 'Security check': 'Passed with notes', Checked: expect.stringContaining('2026') });
    expect(text()).not.toContain(TITLE);
    const found = part('What the security check found');
    expect([...found.querySelectorAll('void-state')].map((s) => s.textContent!.trim())).toEqual(['Small', 'Small', 'Small']);
    expect(found.textContent).toContain('Update to 1.2.1.');
    unmount(el);
    await open();
    expect(text()).not.toContain('Problem found');
    expect(text()).not.toContain(LOOK);
  });

  it.each(['HIGH', 'UNSPECIFIED', 'FROM_THE_FUTURE'])('are serious if one is %s', async (severity) => {
    advise(advisory('CVE-1', 'LOW'), advisory('CVE-2', severity));
    await open(WIKI);
    expect(head()['Security check']).toBe('Problem found');
    expect(text()).toContain(TITLE);
  });

  it('never call an installation safe', async () => {
    // Nothing is known about it.
    instead = ({ path }) => (path === `${WIKI}/advisories` ? { schema_version: 1 } : undefined);
    await open(WIKI);
    expect(head()['Security check']).toBe('Not checked yet');
    expect(head()).not.toHaveProperty('Checked');
    unmount(el);
    // No advisory is about it, which is no promise. The same goes if they can't be read.
    for (const answer of [{ schema_version: 1, generated_at: '2026-12-21T11:45:00Z' }, [503, {}]]) {
      instead = ({ path }) => (path === `${WIKI}/advisories` ? answer : undefined);
      await open(WIKI);
      expect(head()).not.toHaveProperty('Security check');
      expect(text()).not.toContain('Passed');
      expect(text()).not.toContain(TITLE);
      unmount(el);
    }
  });
});
