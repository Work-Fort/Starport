// SPDX-License-Identifier: Apache-2.0
// Finding an app in a catalog and installing it, as `starport catalog` and `starport install` do.
import { fromWireJson, CatalogSchema, type CatalogSource } from '@workfort/proto';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import contract from '../../internal/infra/apiclient/testdata/armory_catalog.json';
import { fits, obstacles, readable, type App } from '../src/catalog';
import { mount, unmount } from '../src/index';
import { parsePlace, placeHref } from '../src/route';

const sha = (c: string) => `sha256:${c.repeat(64)}`;
const image = (platform: string, c: string) => ({
  platform, platform_manifest_digest: sha(c), manifest_media_type: 'application/vnd.oci.image.manifest.v1+json',
  manifest_size_bytes: '500', config_digest: sha('c'), config_size_bytes: '100', total_size_bytes: '2048',
});
/** An app with a variable of each kind, which can be installed. */
const wiki = (more: object = {}, container: object = {}) => ({
  id: 'org-wiki', name: 'wiki', label: 'Wiki', version: '1.2.0', tagline: 'Pages for teams', description: 'Write together.',
  category: 'productivity', author: { name: 'Org' }, license: 'Apache-2.0', repo_url: 'https://example.com/wiki', docs_url: 'javascript:alert(1)',
  tags: ['notes'], commands: [], entry_digest: sha('e'),
  container: {
    image: 'registry.example/org/wiki:1.2.0', platforms: ['linux/amd64', 'linux/arm64'], port: 8080, health_path: '/ready', volumes: [],
    env: [
      { name: 'TITLE', default: 'Our wiki', description: 'Shown at the top' },
      { name: 'ISSUER', required: true, default: '${WORKFORT_OIDC_ISSUER}', description: 'Who signs people in' },
      { name: 'SIGNING_KEY', required: true, secret: true, generate: 'random32', description: 'Signs links' },
    ],
    ...container,
  },
  release_artifacts: { release_id: 'rel_1', artifact_base_url: 'https://objects.example/v1', source_index_digest: sha('9'), platforms: [image('linux/amd64', 'a'), image('linux/arm64', 'b')] },
  ...more,
});
const simple = (id: string, name: string) => wiki({ id, name: id, label: name, tagline: `${name} it is`, tags: [], release_artifacts: { ...wiki().release_artifacts, platforms: [image('linux/amd64', 'a')] } }, { env: [] });

const CATALOG = 'https://apps.example/catalog.json';
const PAGE = '/catalog/cat_1/org-wiki';
const HOME = '/forts/home/api/starport/api/v1';

interface Call {
  method: string;
  url: string;
  init: RequestInit;
  body: any;
}
let el: HTMLElement;
let calls: Call[];
let answers: Record<string, unknown>;
let permissions: string[];
/** What a change gets for an answer. */
let accept: () => unknown;

const settle = () => vi.advanceTimersByTimeAsync(50);
const text = () => el.textContent!.replace(/\s+/g, ' ');
const posts = () => calls.filter((c) => c.method !== 'GET');
const dialog = () => el.querySelector('void-dialog');
const send = (on: Element, type: string, detail?: unknown) => {
  on.dispatchEvent(new CustomEvent(type, { detail, bubbles: true, cancelable: true }));
  return settle();
};
const button = (name: string) => [...el.querySelectorAll('void-button')].find((b) => (b.getAttribute('aria-label') ?? b.textContent!.trim()) === name) as (Element & { disabled: boolean }) | undefined;
const press = (name: string) => send(button(name)!, 'void-click');
const submit = () => send(dialog()!.querySelector('form')!, 'submit');
const field = (label: string) => [...dialog()!.querySelectorAll('void-field')].find((f) => f.getAttribute('label') === label)!;
const fill = (label: string, value: string) => send(field(label).querySelector('void-input')!, 'void-input', { value });
const pick = (label: string, value: string) => {
  const select = field(label).querySelector('select')!;
  select.value = value;
  select.dispatchEvent(new Event('change', { bubbles: true }));
  return settle();
};
const search = (value: string) => send(el.querySelector('void-toolbar void-input')!, 'void-input', { value });
const titles = () => [...el.querySelectorAll('void-card [role=heading]')].map((t) => t.textContent!.trim());
const alerts = (within: Element = el) => [...within.querySelectorAll('void-alert')].map((a) => a.querySelector('void-alert-title')!.textContent);
const alert = (title: string) => [...el.querySelectorAll('void-alert')].find((a) => a.querySelector('void-alert-title')!.textContent === title);
const publish = (...apps: object[]) => (answers[CATALOG] = { schema_version: 1, updated_at: '2026-12-30T11:00:00Z', apps });
async function open(route: string) {
  mount(el, { fort: 'home', apiBase: '/forts/home/api/starport', connected: true, route: `/forts/home/starport${route}` });
  await settle();
}
/** Enters all that the wiki needs. */
async function complete() {
  await fill('Container Images repository', 'img_1');
  await pick('Platform', 'linux/arm64');
  await fill('ISSUER', 'https://id.example');
  await fill('Secret ID', 'sec_wiki');
  await fill('Version', 'v1');
  await fill('UID', '1000');
  await fill('Mode', '0440');
}

beforeEach(() => {
  vi.useFakeTimers();
  el = document.body.appendChild(document.createElement('div'));
  calls = [];
  permissions = ['starport:write'];
  accept = () => [202, { operation_id: 'spo_1', project_id: 'prj_a', installation_id: 'spi_1' }];
  answers = { '/forts/home/api/catalog-sources': { catalog_sources: [{ id: 'cat_1', name: 'Example apps', url: CATALOG }] } };
  publish(wiki(), simple('board', 'Board'));
  vi.stubGlobal('fetch', async (url: string, init: RequestInit) => {
    calls.push({ method: init.method!, url, init, body: init.body ? JSON.parse(init.body as string) : undefined });
    const got =
      init.method === 'POST' ? accept()
      : url === `${HOME}/projects` ? { principal: 'user:ann', projects: [{ project_id: 'prj_a', permissions, installation_grants: { spi_1: ['starport:admin'] } }] }
      : url.startsWith(`${HOME}/projects/prj_a/installations?`) ? {}
      : (answers[url] ?? [404, { message: 'unknown service' }]);
    if (got instanceof Error) throw got;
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

describe('the app catalog', () => {
  it('is reached from the installations, with at most 4 controls in the row', async () => {
    await open('');
    const row = [...el.querySelectorAll('void-page-head void-actions void-button')].map((b) => b.textContent!.trim());
    expect(row).toEqual(['Refresh', 'Browse catalog', 'New installation']);
    await press('Browse catalog');
    expect(window.location.pathname).toBe('/forts/home/starport/catalog');
    expect(el.querySelector('h1')!.textContent).toBe('App catalog');
    for (const line of el.querySelectorAll('void-actions, void-toolbar, void-card')) {
      expect(line.querySelectorAll('void-button, void-input, void-select, a').length).toBeLessThanOrEqual(4);
    }
  });

  it('finds the apps that have every word, like catalog search', async () => {
    await open('/catalog');
    expect(titles()).toEqual(['Board', 'Wiki']);
    const input = el.querySelector('void-toolbar void-input')!;
    expect([input.getAttribute('placeholder'), input.getAttribute('aria-label')]).toEqual(['Search apps', 'Search apps']);
    await search('NOTES teams');
    expect(titles()).toEqual(['Wiki']);
    await search('notes board');
    expect(titles()).toEqual([]);
    expect(text()).toContain('No matching apps');
  });

  it('shows only the apps of a category', async () => {
    publish(wiki(), wiki({ id: 'cam', label: 'Cam', category: 'media' }));
    await open('/catalog');
    const select = el.querySelector('void-toolbar select') as HTMLSelectElement;
    expect([...select.options].map((o) => o.textContent)).toEqual(['All categories', 'media', 'productivity']);
    const choose = (value: string) => {
      select.value = value;
      select.dispatchEvent(new Event('change', { bubbles: true }));
      return settle();
    };
    await choose('media');
    expect(titles()).toEqual(['Cam']);
    await search('wiki.example');
    expect(titles()).toEqual([]);
    await search('');
    await choose('');
    expect(titles()).toEqual(['Cam', 'Wiki']);
    // One that is gone after a refresh hides nothing.
    await choose('media');
    publish(wiki());
    await press('Refresh');
    expect(titles()).toEqual(['Wiki']);
    expect(select.value).toBe('');
  });

  it('shows who made an app and at most 2 tags on its card, with the others behind a button', async () => {
    publish(wiki({ tags: ['notes', 'productivity', 'pages'], icon_url: 'https://example.com/wiki.png' }), wiki({ id: 'cam', label: 'Web cam', version: 'v2', tags: ['photos'], icon_url: 'javascript:alert(1)' }));
    await open('/catalog');
    const [cam, full] = [...el.querySelectorAll('void-card')];
    const badges = (within: Element) => [...within.querySelectorAll('void-badge')].map((b) => b.textContent);
    expect(full!.textContent).toContain('v1.2.0 by Org');
    expect(cam!.textContent).toContain('v2 by Org');
    const more = full!.querySelector('void-popover-content')!;
    expect(badges(full!).slice(0, 2)).toEqual(['productivity', 'notes']);
    expect(badges(full!)).toHaveLength(2 + badges(more).length);
    expect(badges(more)).toEqual(['productivity', 'notes', 'pages']);
    expect(badges(cam!)).toEqual(['productivity', 'photos']);
    expect(cam!.querySelector('void-popover')).toBeNull();
    const icons = [full!, cam!].map((c) => c.querySelector('void-avatar')!);
    expect(icons.map((i) => [i.getAttribute('src'), i.getAttribute('initials')])).toEqual([['https://example.com/wiki.png', 'W'], [null, 'WC']]);
    expect(icons.map((i) => i.getAttribute('shape'))).toEqual(['square', 'square']);
    // The link in the title covers the card, so the button for the tags has to be in the footer, above it.
    expect(full!.querySelector('void-card-title a')).not.toBeNull();
    expect(full!.querySelector('void-popover')!.closest('void-card-footer')).not.toBeNull();
  });

  it('reads the approved catalogs only, and gives them no credentials', async () => {
    await open('/catalog');
    const [catalog] = calls.filter((c) => !c.url.startsWith('/'));
    expect(catalog!.url).toBe(CATALOG);
    expect(catalog!.init).toMatchObject({ credentials: 'omit', redirect: 'error', referrerPolicy: 'no-referrer' });
    unmount(el);
    calls = [];
    answers['/forts/home/api/catalog-sources'] = {};
    await open('/catalog');
    expect(calls.map((c) => c.url)).toEqual(['/forts/home/api/catalog-sources']);
    expect(text()).toContain('No app catalogs are configured for this Fort.');
  });

  it('warns about a catalog without encryption, and shows it anyway', async () => {
    const lan = 'http://apps.lan/catalog.json';
    answers['/forts/home/api/catalog-sources'] = { catalog_sources: [{ id: 'cat_2', name: 'LAN', url: lan }] };
    answers[lan] = answers[CATALOG];
    await open('/catalog');
    expect(alerts()).toEqual(['LAN']);
    expect(titles()).toEqual(['Board', 'Wiki']);
  });

  it('shows the others when a catalog gives no answer, and says so', async () => {
    answers['/forts/home/api/catalog-sources'] = {
      catalog_sources: [{ id: 'cat_1', name: 'Example apps', url: CATALOG }, { id: 'cat_2', name: 'Gone', url: 'https://gone.example/catalog.json' }, { id: 'cat_3', name: 'Odd', url: 'https://ann:pw@odd.example/' }],
    };
    await open('/catalog');
    expect(titles()).toEqual(['Board', 'Wiki']);
    expect(alert("Some catalogs can't be shown")!.textContent).toContain('Gone, Odd');
    expect(calls.some((c) => c.url.includes('odd.example'))).toBe(false);
  });

  it('says when it is not known which catalogs are approved', async () => {
    delete answers['/forts/home/api/catalog-sources'];
    await open('/catalog');
    expect(alerts()).toEqual(['Something went wrong']);
    expect(text()).not.toContain('No app catalogs');
    expect(button('Try again')).toBeDefined();
  });

  it('shows an app with its images and what it needs, like catalog show', async () => {
    await open('/catalog');
    await search('wiki');
    el.querySelector<HTMLElement>('void-card [role=heading] a')!.click();
    await settle();
    expect(window.location.pathname).toBe(`/forts/home/starport${PAGE}`);
    expect(el.querySelector('h1')!.textContent).toBe('Wiki');
    for (const what of ['1.2.0', 'Example apps', 'linux/arm64', '2 KiB', 'SIGNING_KEY', 'Who signs people in']) expect(text()).toContain(what);
    expect([...el.querySelectorAll('h2')].map((h) => h.textContent)).toEqual(['About', 'Images', 'Variables']); // it has no volumes
    const facts = el.querySelector('void-split > void-card:last-child void-description-list')!;
    expect([...facts.querySelectorAll('dt')].map((d) => d.textContent)).toEqual(['Security check', 'Source', 'Version', 'Made by', 'License', 'Links', 'Tags']);
    // What the catalog leaves out is said in a word.
    expect([...el.querySelectorAll('tr')].find((row) => row.textContent!.includes('SIGNING_KEY'))!.querySelectorAll('td')[3]!.textContent).toBe('None');
    expect(text()).not.toContain('—');
    // Only what a variable is for wraps: it is what makes the table too wide.
    expect([...[...el.querySelectorAll('tr')].find((row) => row.textContent!.includes('SIGNING_KEY'))!.querySelectorAll('td')].map((d) => d.style.whiteSpace)).toEqual(['', '', '', '', 'normal']);
    // Links are the catalog's: only those to websites are links.
    expect([...el.querySelectorAll('a[target]')].map((a) => a.getAttribute('href'))).toEqual(['https://example.com/wiki']);
  });

  it('has an address for each app', () => {
    const at = { view: 'catalog', of: { catalog: 'a/b', app: 'c d' } } as const;
    expect(parsePlace(placeHref('home', at))).toEqual(at);
    expect(parsePlace('/starport/catalog')).toEqual({ view: 'catalog' });
    expect(parsePlace('/starport/catalog/one')).toEqual({ view: 'installations' });
  });
});

describe('the security check of an app', () => {
  const counts = { critical: 0, high: 0, medium: 0, low: 0, info: 0 };
  const scan = (more: object) => ({ status: 'passed', scanned_at: '2027-01-02T03:04:05Z', severity_counts: counts, missing_coverage: [], waived: false, installs_paused: false, ...more });
  const facts = () => Object.fromEntries([...el.querySelectorAll('void-split > void-card dl > div')].map((d) => [d.querySelector('dt')!.textContent, d.querySelector('dd')!]));
  const disabled = () => (button('Install') as unknown as { disabled: boolean }).disabled;
  const TITLE = 'A serious problem was found in this version';

  it.each([
    ['Passed', 'success', scan({})],
    ['Passed with notes', 'success', scan({ status: 'advisories' })],
    ['Problem found', 'error', scan({ status: 'failed', installs_paused: true })],
    ['Allowed with a known problem', 'warning', scan({ status: 'failed', waived: true, waiver_disclosure: 'It is never reached.' })],
    ['Check is out of date', 'default', scan({ status: 'stale' })],
    ['Check is out of date', 'default', scan({ status: 'outdated' })],
    ['Check did not finish', 'default', scan({ status: 'inconclusive' })],
    ['Not checked yet', 'default', undefined],
    ['Not checked yet', 'default', scan({ status: 'from_the_future' })],
    // A pass isn't one while installing is paused.
    ['Problem found', 'error', scan({ installs_paused: true })],
  ])('says %s (%s)', async (label, color, security_scan) => {
    publish(wiki({ security_scan }));
    await open(PAGE);
    const state = facts()['Security check']!.querySelector('void-state')!;
    expect([state.textContent!.trim(), state.getAttribute('color')]).toEqual([label, color]);
    expect('Checked' in facts()).toBe(security_scan !== undefined);
    // Only a serious problem keeps it from being installed.
    const paused = (security_scan as { installs_paused?: boolean } | undefined)?.installs_paused ?? false;
    expect(disabled()).toBe(paused);
    expect(alerts().includes(TITLE)).toBe(paused);
    expect(text()).not.toContain('—');
  });

  it('pauses installing, and shows what was found as plain text', async () => {
    const finding = (code: string, severity: string, more: object = {}) => ({ code, category: 'vulnerability', severity: `SECURITY_SCAN_SEVERITY_${severity}`, summary: `${code} is bad <b>here</b>`, ...more });
    publish(wiki({ security_scan: scan({ status: 'failed', installs_paused: true, findings: [finding('CVE-1', 'CRITICAL', { component: 'openssl@3.0.1', location: '/usr/lib', remediation: 'Update openssl.' }), finding('CVE-2', 'LOW'), finding('CVE-3', 'NEW')] }) }));
    await open(PAGE);
    const notice = alert(TITLE)!;
    expect(notice.getAttribute('color')).toBe('error');
    expect(notice.querySelector('void-alert-description')!.textContent).toBe('Installing is paused until the problem is fixed.');
    await press('Install');
    expect(dialog()).toBeNull();
    const section = [...el.querySelectorAll('void-section')].find((s) => s.querySelector('h2')?.textContent === 'What the security check found')!;
    expect([...section.querySelectorAll('void-state')].map((s) => [s.textContent!.trim(), s.getAttribute('color')])).toEqual([['Serious', 'error'], ['Small', 'warning'], ['Serious', 'error']]);
    for (const what of ['CVE-1 is bad <b>here</b>', 'openssl@3.0.1 · /usr/lib', 'Update openssl.']) expect(section.textContent).toContain(what);
  });

  it('shows the reason of an exception', async () => {
    publish(wiki({ security_scan: scan({ status: 'failed', waived: true, waiver_disclosure: 'It is never reached.' }) }));
    await open(PAGE);
    expect(alert('Allowed with a known problem')!.textContent).toContain('It is never reached.');
  });

  it('believes Starport when the catalog that it read was too old', async () => {
    publish(wiki({ security_scan: scan({}) }));
    await open(PAGE);
    await press('Install');
    await complete();
    accept = () => [403, { code: 'STARPORT_ERROR_CODE_PERMISSION_DENIED', message: 'paused', field: 'artifact_imports[0].entry_digest' }];
    await submit();
    expect(alerts(dialog()!)).toEqual([TITLE]);
    expect(dialog()!.textContent).toContain('Installing is paused until the problem is fixed.');
  });
});

describe('Install', () => {
  it('is offered only to those who may write to a whole project', async () => {
    for (const [have, offered] of [[['starport:read', 'starport:run_job'], false], [['starport:write'], true], [['starport:admin'], true]] as const) {
      permissions = [...have]; // besides, they are admin of one installation
      await open(PAGE);
      expect(button('Install') !== undefined, have.join()).toBe(offered);
      unmount(el);
    }
  });

  it('sends the pinned image, where it comes from and the import', async () => {
    await open(PAGE);
    await press('Install');
    expect(dialog()!.querySelector('void-dialog-title')!.textContent).toBe('Install Wiki');
    expect([...dialog()!.querySelectorAll('void-field')].slice(0, 3).map((f) => f.getAttribute('label'))).toEqual(['Project', 'Slug', 'Display name']);
    await complete();
    await submit();
    expect(dialog()).toBeNull();
    const at = { catalog_id: 'cat_1', entry_id: 'org-wiki', entry_digest: sha('e') };
    expect(posts()).toHaveLength(1);
    expect(posts()[0]!.url).toBe(`${HOME}/projects/prj_a/installations`);
    expect(posts()[0]!.body).toEqual({
      idempotency_key: expect.stringMatching(/^[0-9a-f-]{36}$/),
      slug: 'wiki',
      display_name: 'Wiki',
      release: {
        components: [
          {
            name: 'wiki',
            role: 'COMPONENT_ROLE_FRONT',
            image: { factory_repository_id: 'img_1', digest: sha('b') },
            ports: [{ name: 'http', port: 8080, protocol: 'PORT_PROTOCOL_HTTP', publishable: true }],
            readiness: { port_name: 'http', path: '/ready' },
            resources: { cores: 1, memory_mib: 512 },
            env: { TITLE: 'Our wiki', ISSUER: 'https://id.example', SIGNING_KEY_FILE: '/run/nexus/secrets/signing_key' },
            secret_files: [{ filename: 'signing_key', ref_id: 'sec_wiki', version: 'v1', mode: 0o440, uid: 1000 }],
          },
        ],
        catalog_source: { ...at, entry_version: '1.2.0' },
      },
      artifact_imports: [{ ...at, release_id: 'rel_1', platform: 'linux/arm64', platform_manifest_digest: sha('b'), target_image_repo_id: 'img_1', source_index_digest: sha('9') }],
    });
  });

  it('refuses missing inputs all at once, before anything is sent', async () => {
    await open(PAGE);
    await press('Install');
    await fill('Slug', ' ');
    await submit();
    expect(alerts(dialog()!)).toEqual(["Can't install this app yet"]);
    const said = alert("Can't install this app yet")!.textContent;
    for (const what of ['Slug is needed.', 'Container Images repository is needed.', 'Platform is needed.', 'ISSUER is needed', 'The app needs the secret SIGNING_KEY.']) expect(said).toContain(what);
    await fill('Slug', 'wiki');
    await complete();
    await fill('UID', 'root');
    await submit();
    expect(alert("Can't install this app yet")!.textContent).toContain("SIGNING_KEY: UID isn't a number.");
    expect(posts()).toEqual([]);
  });

  it('says what to enter where only the Fort knows, and where the image goes', async () => {
    await open(PAGE);
    await press('Install');
    const helper = (label: string) => field(label).querySelector('void-field-helper')!.textContent;
    expect(helper('ISSUER')).toBe("Who signs people in. Enter your Fort's value (replaces ${WORKFORT_OIDC_ISSUER}).");
    expect((field('ISSUER').querySelector('void-input') as unknown as { value: string }).value).toBe('');
    expect(helper('Container Images repository')).toBe("Container Images repository ID where Apps will store this app's image (for example, img_...).");
    expect(field('Platform').querySelector('option')!.textContent).toBe('Choose a platform');
    expect([...dialog()!.querySelectorAll('void-collapsible-trigger')].map((c) => c.textContent)).toEqual(['File options', 'Resources', 'Show release spec']);
    expect(button('Cancel')!.getAttribute('variant')).toBe('outline');
  });

  it('never takes a secret as a variable', async () => {
    await open(PAGE);
    await press('Install');
    expect(field('SIGNING_KEY')).toBeUndefined();
    expect([...dialog()!.querySelectorAll('legend')].map((l) => l.textContent)).toEqual(['SIGNING_KEY']);
  });

  it.each([
    ['data', { name: 'data', mount_path: '/data', kind: 'data' }, "The app needs a volume at /data (volume data), which Apps can't provide yet."],
    ['a directory', { name: 'data', mount_path: '/data', kind: 'bind' }, "The app needs a host directory at /data (volume data), which Apps can't provide."],
  ])('refuses an app that needs %s, before anything is sent', async (_, volume, why) => {
    publish(wiki({}, { volumes: [volume] }));
    await open(PAGE);
    expect(alert("Can't install this app yet")!.textContent).toContain(why);
    // The warning sign comes with the color: one of our own would be a second.
    expect(alert("Can't install this app yet")!.getAttribute('color')).toBe('warning');
    expect(alert("Can't install this app yet")!.querySelector('svg')).toBeNull();
    expect(button('Install')!.disabled).toBe(true);
    await press('Install');
    expect(dialog()).toBeNull();
    expect(posts()).toEqual([]);
  });

  it('leaves an optional directory out', async () => {
    publish(wiki({}, { volumes: [{ name: 'extras', mount_path: '/extras', kind: 'bind', required: false }] }));
    await open(PAGE);
    expect(button('Install')!.disabled).toBe(false);
  });

  it('is the same request with the same key when it is tried again', async () => {
    accept = () => new TypeError('lost');
    await open(PAGE);
    await press('Install');
    await complete();
    await submit();
    expect(alerts(dialog()!)).toEqual(["That didn't work"]);
    accept = () => [202, { operation_id: 'spo_1', project_id: 'prj_a', installation_id: 'spi_1' }];
    await submit();
    expect(dialog()).toBeNull();
    const [first, second] = posts();
    expect(second!.body).toEqual(first!.body);
  });

  it('has another key for another request', async () => {
    accept = () => new TypeError('lost');
    await open(PAGE);
    await press('Install');
    await complete();
    await submit();
    await fill('Slug', 'wiki-2');
    await submit();
    const [first, second] = posts();
    expect(second!.body.idempotency_key).not.toBe(first!.body.idempotency_key);
  });

  it('says when the project has no enrollment for the slug', async () => {
    accept = () => [403, { code: 'STARPORT_ERROR_CODE_PERMISSION_DENIED', message: 'no' }];
    await open(PAGE);
    await press('Install');
    await complete();
    await submit();
    expect(alert("Can't install this app yet")!.textContent).toContain('no free enrollment for the slug wiki');
    // Without the permission, that is what is missing.
    permissions = ['starport:read'];
    await submit();
    expect(alerts(dialog()!)).toEqual(["That didn't work"]);
  });

  it('keeps the release closed at first, and shows it as it is now', async () => {
    await open(PAGE);
    await press('Install');
    const code = () => dialog()!.querySelector('void-code')!;
    const box = code().closest('void-collapsible')!;
    expect(box.querySelector('void-collapsible-trigger')!.textContent).toBe('Show release spec');
    expect(box.hasAttribute('open')).toBe(false);
    expect(code().getAttribute('language')).toBe('json');
    await complete();
    const shown = JSON.parse(code().querySelector('pre > code')!.textContent!);
    await submit();
    expect(shown).toEqual(posts()[0]!.body.release);
  });

  const STARTED = 'Installation started. Waiting for components to become ready.';
  const OPERATION = `${HOME}/projects/prj_a/installations/spi_1/operations/spo_1`;
  const STATUS = `${HOME}/projects/prj_a/installations/spi_1/status`;
  const status = (health: string, state = 'RUNNING') => ({ lifecycle_state: `INSTALLATION_LIFECYCLE_STATE_${state}`, desired_state: 'INSTALLATION_DESIRED_STATE_RUNNING', components: [{ name: 'wiki', health: `COMPONENT_HEALTH_${health}` }] });
  const start = async () => {
    await open(PAGE);
    await press('Install');
    await complete();
    await submit();
  };

  it('is not said to run until all components are healthy', async () => {
    answers[OPERATION] = { operation_id: 'spo_1', state: 'OPERATION_STATE_RUNNING' };
    await start();
    expect(alerts()).toEqual([STARTED]);
    expect([alert(STARTED)!.querySelectorAll('void-spinner').length, el.querySelector('void-progress')]).toEqual([1, null]);
    const link = alert(STARTED)!.querySelector('a')!;
    expect([link.textContent, link.getAttribute('href')]).toEqual(['View installation', '/forts/home/starport/projects/prj_a/installations/spi_1']);
    answers[OPERATION] = { operation_id: 'spo_1', state: 'OPERATION_STATE_SUCCEEDED' };
    answers[STATUS] = status('STARTING');
    await vi.advanceTimersByTimeAsync(3100);
    expect(alerts()).toEqual([STARTED]);
    answers[STATUS] = status('HEALTHY');
    await vi.advanceTimersByTimeAsync(3100);
    expect(alerts()).toEqual(['Running']);
    expect(alert('Running')!.querySelector('a')!.getAttribute('href')).toBe('/forts/home/starport/projects/prj_a/installations/spi_1');
    const asked = calls.length;
    await vi.advanceTimersByTimeAsync(10_000);
    expect(calls).toHaveLength(asked);
  });

  it('says why it failed', async () => {
    answers[OPERATION] = { operation_id: 'spo_1', state: 'OPERATION_STATE_FAILED', error: { code: 'STARPORT_ERROR_CODE_INTERNAL', message: 'The image is another one.' } };
    await start();
    expect(alerts()).toEqual(['Failed']);
    expect(alert('Failed')!.textContent).toContain('The image is another one.');
  });
});

describe('the contract of Armory', () => {
  const source = { id: 'cat_1', name: '', url: CATALOG } as CatalogSource;
  const [full, minimal, single] = fromWireJson(CatalogSchema, contract as never).apps.map((entry): App => ({ source, entry }));

  it('says which of its apps can be installed, as the command does', () => {
    expect(obstacles(full!.entry)).toHaveLength(2); // its data, and a directory that isn't optional
    expect(obstacles(minimal!.entry)).toEqual([]);
    expect(obstacles(single!.entry)).toEqual([]);
    expect(fits(single!, 'single example')).toBe(true);
  });

  it('has the addresses that Pylon takes', () => {
    expect(['https://a/c.json', 'http://10.0.0.1/c.json', 'ftp://a/c', 'https://ann:pw@a/c.json', 'c.json'].map(readable)).toEqual([true, true, false, false, false]);
  });
});
