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
    expect(manifest).toEqual({ name: 'starport', label: 'Starport', route: '/starport', display: 'nav', icon: 'rocket' });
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
    el.querySelector<HTMLElement>('tbody a')!.click();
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
    const rows = [...el.querySelectorAll('tbody tr')].map((r) => r.textContent);
    expect(rows).toHaveLength(2);
    expect(rows[0]).toContain('Company blog');
    expect(rows[0]).toContain('Stopped');
    expect(rows[1]).toContain('Team wiki');
    expect(rows[1]).toContain('Running');
  });

  it('can be searched, and narrowed down to a project', async () => {
    await open();
    await type('wiki', el);
    expect(el.querySelectorAll('tbody tr')).toHaveLength(1);
    await type('nothing like it', el);
    expect(text()).toContain('No matching installations');
    await type('', el);
    const select = el.querySelector('select')!;
    select.value = 'prj_web';
    select.dispatchEvent(new Event('change', { bubbles: true }));
    await settle();
    expect(el.querySelectorAll('tbody tr')).toHaveLength(1);
    expect([...select.options].map((o) => o.value)).toEqual(['', 'prj_docs', 'prj_web']);
    await send(el.querySelector('void-switch')!, 'void-change', { checked: true });
    expect(calls.some((c) => c.path.startsWith('/projects/prj_web/') && c.path.includes('include_uninstalled=true'))).toBe(true);
  });

  it('show what is under way', async () => {
    instead = ({ path }) => (path.endsWith('spi_wiki01/status') ? { ...fixture('wiki-status'), current_operation_id: 'spo_9' } : undefined);
    await open();
    expect(text()).toContain('In progress');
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

describe('a state', () => {
  const states = () => [...el.querySelectorAll('void-state')].map((s) => `${s.textContent} ${s.getAttribute('color')}`);
  /** Only the generation in the list is a badge, and it isn't filled. */
  const filled = () => [...el.querySelectorAll('void-badge')].filter((b) => b.getAttribute('variant') !== 'outline');

  it('State renders void-state, not a filled void-badge', async () => {
    await open();
    expect(states()).toEqual(expect.arrayContaining(['Running success', 'Stopped default']));
    expect(filled()).toEqual([]);
    unmount(el);
    for (const [tab, want] of [
      ['overview', ['Running success', 'Healthy success', 'Bound success', 'Verified success', 'Pinned success']],
      ['revisions', ['Active success']],
      ['operations', ['Succeeded success', 'Failed error']],
      ['database', ['Completed success']],
      ['jobs', ['Succeeded success']],
    ] as const) {
      await open(`${WIKI}?tab=${tab}`);
      expect(states(), tab).toEqual(expect.arrayContaining([...want]));
      expect(filled(), tab).toEqual([]);
      unmount(el);
    }
  });

  it('In progress renders void-state', async () => {
    instead = ({ path }) => (path.endsWith('spi_wiki01/status') ? { ...fixture('wiki-status'), current_operation_id: 'spo_9' } : undefined);
    await open();
    expect(states()).toContain('In progress info');
    expect(filled()).toEqual([]);
  });
});

describe('the summary of an installation', () => {
  /** The labels and values above the tabs. */
  const summary = () => Object.fromEntries([...el.querySelectorAll('void-description-list')].filter((l) => !l.closest('void-tabs')).flatMap((l) => [...l.querySelectorAll('dl > div')]).map((d) => [d.querySelector('dt')!.textContent, d.querySelector('dd')!.textContent]));
  const status = (lifecycle: string, desired: string) => {
    instead = ({ path }) =>
      path === `${WIKI}/status`
        ? { ...fixture('wiki-status'), lifecycle_state: `INSTALLATION_LIFECYCLE_STATE_${lifecycle}`, desired_state: `INSTALLATION_DESIRED_STATE_${desired}` }
        : undefined;
  };

  it.each([
    ['RUNNING', 'Running'],
    ['STOPPED', 'Stopped'],
  ])('hides Desired state when it matches State: %s', async (state, label) => {
    status(state, state);
    await open(WIKI);
    expect(summary()).toEqual({ State: label, 'Active revision': expect.any(String) });
  });

  it.each([
    ['STOPPING', 'STOPPED', 'Stopping', 'Stopped'],
    ['FAILED', 'RUNNING', 'Failed', 'Running'],
    ['STOPPED', 'RUNNING', 'Stopped', 'Running'],
  ])('shows Desired state when it differs from State: %s, %s', async (state, wanted, label, desired) => {
    status(state, wanted);
    await open(WIKI);
    expect(summary()).toMatchObject({ State: label, 'Desired state': desired });
  });

  it('leaves the generation to the end of the overview', async () => {
    await open(WIKI);
    expect(Object.keys(summary()).join()).not.toContain('Generation');
    const last = el.querySelector('void-tabs-content[value=overview] > void-stack')!.lastElementChild!;
    expect(last.textContent).toBe('Generation (observed / desired)3 / 3');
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
    expect(await offered('revisions')).toEqual(['Stop', 'More actions', 'Roll back']);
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

describe('the layout', () => {
  /** What people can operate in a row. A closed menu counts as its button. */
  const inline = (row: Element) =>
    [...row.querySelectorAll('void-button, void-switch, void-input, void-select, void-dropdown-menu-item, a')].filter((c) => !c.closest('void-dropdown-menu-content'));
  const ROWS = 'void-actions, void-toolbar, void-page-head, void-section-head, void-dialog-actions, void-alert-actions, tbody tr';

  it('never puts more than 4 controls in a row', async () => {
    as('starport:admin');
    const seen = new Set<string>();
    for (const route of ['', ...['overview', 'revisions', 'operations', 'database', 'jobs'].map((t) => `${WIKI}?tab=${t}`)]) {
      await open(route);
      for (const row of el.querySelectorAll(ROWS)) {
        seen.add(row.localName);
        expect(inline(row).length, `${row.localName} at ${route || '/'}`).toBeLessThanOrEqual(4);
      }
      unmount(el);
    }
    expect([...seen]).toEqual(expect.arrayContaining(['void-actions', 'void-toolbar', 'void-page-head', 'void-section-head', 'tr']));
  });

  it('keeps the filters to a project, a search and a switch', async () => {
    await open();
    expect(inline(el.querySelector('void-toolbar')!).map((c) => c.localName)).toEqual(['void-select', 'void-input', 'void-switch']);
  });
});

describe('the errors', () => {
  it.each([
    [401, 'Not signed in'],
    [403, 'Access denied'],
    [404, 'Not found'],
    [400, 'Something went wrong'],
    [503, 'Starport is unreachable'],
  ])('with status %i are titled %s', async (status, title) => {
    instead = () => [status, {}];
    await open();
    expect(el.querySelector('void-alert-title')!.textContent).toBe(title);
    expect(buttons('Try again')).toHaveLength(1);
  });
});
