// SPDX-License-Identifier: Apache-2.0
import { InstallationSchema, StarportErrorCode } from '@workfort/proto';
import { create } from '@bufbuild/protobuf';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { APIError, createClient, createKeys } from '../src/client';
import { bytes, lifecycle, moment, short, UNKNOWN } from '../src/format';
import { matches, MOST, readAll } from '../src/installations';
import { includes, may, type ProjectAccess } from '../src/permissions';
import { parsePlace, placeHref, TABS, type Place } from '../src/route';
import { problem } from '../src/ui';

afterEach(() => vi.unstubAllGlobals());

const serve = (answer: (url: string, init: RequestInit) => [number, unknown]) => {
  const fetch = vi.fn(async (url: string, init: RequestInit) => {
    const [status, body] = answer(url, init);
    return new Response(typeof body === 'string' ? body : JSON.stringify(body), { status });
  });
  vi.stubGlobal('fetch', fetch);
  return fetch;
};
const at = { project: 'prj a', id: 'spi_1' };
const signal = new AbortController().signal;

describe('routes', () => {
  it('come back as they were written', () => {
    const places: Place[] = [{ view: 'installations' }, ...TABS.map((tab) => ({ view: 'installation', project: 'a/b ü', id: 'spi?1', tab }) as const)];
    for (const fort of [undefined, 'home']) for (const p of places) expect(parsePlace(placeHref(fort, p))).toEqual(p);
  });

  it('have the form that is documented', () => {
    expect(placeHref('home', { view: 'installation', project: 'prj_1', id: 'spi_1', tab: 'jobs' })).toBe(
      '/forts/home/starport/projects/prj_1/installations/spi_1?tab=jobs',
    );
  });

  it('show the start for anything else', () => {
    for (const r of [undefined, '', '/starport', '/other', '/starport/projects/p', '/starport/projects/%zz/installations/i', '//'])
      expect(parsePlace(r)).toEqual({ view: 'installations' });
    expect(parsePlace('/starport/projects/p/installations/i?tab=nonsense')).toMatchObject({ tab: 'overview' });
  });
});

describe('permissions', () => {
  it('include the lower ones, except those that stand alone', () => {
    expect(includes('starport:admin', 'starport:read')).toBe(true);
    expect(includes('starport:write', 'starport:write')).toBe(true);
    expect(includes('starport:read', 'starport:write')).toBe(false);
    expect(includes('starport:admin', 'starport:run_job')).toBe(false);
    expect(includes('starport:run_job', 'starport:read')).toBe(false);
  });

  it('are those on the project and on the installation itself', () => {
    const access: ProjectAccess = { project_id: 'p', permissions: ['starport:read'], installation_grants: { spi_1: ['starport:admin'] } };
    expect(may(access, 'spi_1', 'starport:write')).toBe(true);
    expect(may(access, 'spi_2', 'starport:write')).toBe(false);
    expect(may(access, 'constructor', 'starport:write')).toBe(false);
    expect(may(undefined, 'spi_1', 'starport:read')).toBe(false);
  });
});

describe('the client', () => {
  it('reads the messages of the contract', async () => {
    const fetch = serve(() => [200, { installation_id: 'spi_1', generation: '9007199254740993', lifecycle_state: 'INSTALLATION_LIFECYCLE_STATE_RUNNING', new_field: 1 }]);
    const i = await createClient('/forts/home/api/starport/').installation(at);
    expect(i.generation).toBe(9007199254740993n);
    expect(lifecycle(i.lifecycleState).label).toBe('Running');
    expect(fetch).toHaveBeenCalledWith('/forts/home/api/starport/api/v1/projects/prj%20a/installations/spi_1', expect.objectContaining({ credentials: 'same-origin' }));
  });

  it('writes the messages of the contract', async () => {
    const fetch = serve(() => [202, { operation_id: 'spo_1' }]);
    const o = await createClient('').rollback(at, { idempotencyKey: 'k', expectedGeneration: 3n }, 'spr_1');
    expect(o.operationId).toBe('spo_1');
    const [url, init] = fetch.mock.calls[0]!;
    expect(url).toBe('/api/v1/projects/prj%20a/installations/spi_1/rollbacks');
    expect(JSON.parse(init.body as string)).toEqual({ idempotency_key: 'k', expected_generation: '3', revision_id: 'spr_1' });
  });

  it('knows the errors of the service', async () => {
    const say = async (status: number, body: unknown): Promise<APIError> => {
      serve(() => [status, body]);
      return createClient('').status(at).then(
        () => expect.unreachable(),
        (e: unknown) => e as APIError,
      );
    };
    const stale = await say(409, { code: 'STARPORT_ERROR_CODE_STALE_GENERATION', message: 'x', current_generation: '4' });
    expect(stale).toMatchObject({ status: 409, code: StarportErrorCode.STALE_GENERATION, unreachable: false });
    expect(problem(stale)).toContain('changed');
    expect(problem(await say(409, { code: 'STARPORT_ERROR_CODE_OPERATION_IN_PROGRESS', message: 'x' }))).toContain('still running');
    expect(problem(await say(403, { code: 'STARPORT_ERROR_CODE_PERMISSION_DENIED', message: 'x' }))).toContain('permission');
    expect(problem(await say(401, { code: 'STARPORT_ERROR_CODE_UNAUTHENTICATED', message: 'x' }))).toContain('Sign in');
    const field = await say(400, { code: 'STARPORT_ERROR_CODE_INVALID_ARGUMENT', message: 'want a name', field: 'target_name' });
    expect(field.field).toBe('target_name');
    expect(problem(field)).toBe('want a name');
    expect(await say(502, '<html>')).toMatchObject({ status: 502, unreachable: true });
    expect(await say(200, 'no JSON')).toMatchObject({ status: 502 });
  });

  it('says when there is no answer', async () => {
    vi.stubGlobal('fetch', () => Promise.reject(new TypeError('failed to fetch')));
    await expect(createClient('').projects()).rejects.toMatchObject({ status: 0, unreachable: true });
  });

  it('keeps the key of a request that is tried again', () => {
    const keyFor = createKeys();
    expect(keyFor('a')).toBe(keyFor('a'));
    expect(keyFor('a')).not.toBe(keyFor('b'));
    expect(createKeys()('a')).not.toBe(keyFor('a'));
    vi.stubGlobal('crypto', { getRandomValues: crypto.getRandomValues.bind(crypto) });
    expect(createKeys()()).toMatch(/^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/);
  });
});

describe('all installations', () => {
  const grant = (project_id: string) => ({ project_id, permissions: ['starport:read'], installation_grants: {} });
  const of = (project_id: string, ...slugs: string[]) => slugs.map((slug) => ({ installation_id: `spi_${slug}`, project_id, slug }));

  it('are those of every page of every project', async () => {
    serve((url) => {
      if (url.endsWith('/projects')) return [200, { principal: 'user:ann', projects: [grant('a'), grant('b'), grant('gone')] }];
      if (url.includes('/gone/')) return [503, {}];
      if (url.includes('/b/')) return [200, { installations: of('b', 'm') }];
      return [200, url.includes('page_token=2') ? { installations: of('a', 'c') } : { installations: of('a', 'z'), next_page_token: '2' }];
    });
    const found = await readAll(createClient(''), '', false, signal);
    expect(found.items.map((i) => i.slug)).toEqual(['c', 'm', 'z']);
    expect(found).toMatchObject({ missing: ['gone'], cut: false });
    expect((await readAll(createClient(''), 'b', false, signal)).items.map((i) => i.slug)).toEqual(['m']);
    await expect(readAll(createClient(''), 'gone', false, signal)).rejects.toMatchObject({ status: 503 });
  });

  it('stop at a limit, and say so', async () => {
    const page = of('a', ...Array.from({ length: 200 }, (_, n) => `s${n}`));
    const fetch = serve((url) => (url.endsWith('/projects') ? [200, { projects: [grant('a')] }] : [200, { installations: page, next_page_token: 'more' }]));
    const found = await readAll(createClient(''), '', false, signal);
    expect(found.items).toHaveLength(MOST);
    expect(found.cut).toBe(true);
    expect(fetch).toHaveBeenCalledTimes(1 + MOST / 200);
  });

  it('are searched by every word', () => {
    const i = create(InstallationSchema, { slug: 'wiki', displayName: 'Team Wiki', projectId: 'prj_docs' });
    expect(matches(i, '')).toBe(true);
    expect(matches(i, 'docs WIKI')).toBe(true);
    expect(matches(i, 'wiki blog')).toBe(false);
  });
});

describe('formats', () => {
  it('are for people', () => {
    expect(bytes(734003200n)).toBe('700 MiB');
    expect(bytes(0n)).toBe('0 B');
    expect(moment(undefined)).toBe(UNKNOWN);
    expect(short(`sha256:${'a'.repeat(64)}`)).toBe('sha256:aaaaaaaaaaaa…');
    expect(short('spi_0123456789abcdef')).toBe('spi_01234567…');
    expect(short('spi_1')).toBe('spi_1');
    expect(lifecycle(99 as never).label).toBe('Unknown');
  });
});
