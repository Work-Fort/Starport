// SPDX-License-Identifier: Apache-2.0
import { create, fromJson, type DescMessage, type JsonValue, type MessageInitShape, type MessageShape } from '@bufbuild/protobuf';
import {
  AdvisoryFeedSchema,
  CatalogSchema,
  CreateDatabaseBackupRequestSchema,
  CreateInstallationRequestSchema,
  fromWireJson,
  InstallationSchema,
  InstallationStatusSchema,
  ListCatalogSourcesResponseSchema,
  ListDatabaseBackupsResponseSchema,
  ListInstallationsResponseSchema,
  ListOneShotJobRunsResponseSchema,
  ListOperationsResponseSchema,
  ListReleaseRevisionsResponseSchema,
  OperationSchema,
  RestoreDatabaseRequestSchema,
  RollbackRequestSchema,
  RolloutRequestSchema,
  RotateDatabaseCredentialsRequestSchema,
  RunOneShotJobRequestSchema,
  StarportErrorCode,
  StarportErrorSchema,
  StartInstallationRequestSchema,
  StopInstallationRequestSchema,
  toWireJson,
  UninstallInstallationRequestSchema,
  type Catalog,
  type CatalogSource,
  type CreateInstallationRequest,
  type DatabaseBackup,
  type Installation,
  OneShotJobPurpose,
  type OneShotJobRun,
  type Operation,
  type ReleaseRevision,
} from '@workfort/proto';
import type { ProjectAccess } from './permissions';

/** An answer that isn't the one asked for. Its status is 0 when none came at all. */
export class APIError extends Error {
  constructor(
    readonly status: number,
    message: string,
    readonly code = StarportErrorCode.UNSPECIFIED,
    /** What the service calls the field of the request that is wrong, or "". */
    readonly field = '',
  ) {
    super(message);
    this.name = 'APIError';
  }

  /** The service said nothing about the question, so what it said before may still hold. */
  get unreachable(): boolean {
    return this.status === 0 || this.status >= 500;
  }
}

export interface Projects {
  principal: string;
  projects: ProjectAccess[];
}

export interface PageRequest {
  token: string;
  size: number;
}

export interface Page<T> {
  items: T[];
  next: string;
}

/** An installation, by its project and ID. */
export interface Ref {
  project: string;
  id: string;
}

/** What every change says: its key, and the generation that the user saw. */
export interface Change {
  idempotencyKey: string;
  expectedGeneration: bigint;
}

/** What a new installation is, besides its release. */
export interface NewInstallation {
  project: string;
  slug: string;
  displayName: string;
}

/**
 * Reads what somebody typed into a request. If it doesn't have the member
 * `part`, it is that member. Unlike in answers, unknown members are errors:
 * they are typos.
 */
function typed<D extends DescMessage>(schema: D, text: string, part: string): MessageShape<D> {
  const json = JSON.parse(text) as JsonValue;
  const whole = typeof json === 'object' && json !== null && Object.hasOwn(json, part);
  return fromJson(schema, whole ? json : { [part]: json });
}

/** Says which part of what was typed is wrong: the service's message alone doesn't. */
async function located<T>(answer: Promise<T>): Promise<T> {
  try {
    return await answer;
  } catch (err) {
    if (err instanceof APIError && err.field) throw new APIError(err.status, `${err.field}: ${err.message}`, err.code, err.field);
    throw err;
  }
}

/** Longer than answers take; a request that hangs is a lost connection. */
const TIMEOUT = 30_000;

export type Client = ReturnType<typeof createClient>;

export function createClient(apiBase: string) {
  const service = apiBase.replace(/\/+$/, '');
  const base = `${service}/api/v1/projects`;
  // What Pylon says is beside the services of a Fort: /forts/{fort}/api/catalog-sources.
  const sources = `${service ? service.replace(/\/[^/]*$/, '') : '/api'}/catalog-sources`;

  /** `init` is for addresses other than those of the service. */
  async function fetchJSON(method: string, address: string, body?: unknown, signal?: AbortSignal, init?: RequestInit): Promise<unknown> {
    let response: Response;
    let text: string;
    try {
      const limit = AbortSignal.timeout(TIMEOUT);
      response = await fetch(address, {
        method,
        headers: { Accept: 'application/json', ...(body === undefined ? {} : { 'Content-Type': 'application/json' }) },
        body: body === undefined ? undefined : JSON.stringify(body),
        credentials: 'same-origin', // Scope's proxy signs the user in
        signal: signal ? AbortSignal.any([signal, limit]) : limit,
        ...init,
      });
      text = await response.text();
    } catch (err) {
      throw new APIError(0, err instanceof Error ? err.message : 'no answer');
    }
    let answer: unknown;
    try {
      answer = JSON.parse(text);
    } catch {
      throw new APIError(response.ok ? 502 : response.status, response.statusText || 'the answer is not JSON');
    }
    if (!response.ok) {
      let message = '';
      let code = StarportErrorCode.UNSPECIFIED;
      let field = '';
      try {
        ({ message, code, field } = fromWireJson(StarportErrorSchema, answer as never));
      } catch {
        // Not from Starport, but from a proxy before it.
      }
      throw new APIError(response.status, message || response.statusText || `status ${response.status}`, code, field);
    }
    return answer;
  }
  const call = (method: string, path: string, body?: unknown, signal?: AbortSignal) => fetchJSON(method, base + path, body, signal);

  async function ask<D extends DescMessage>(schema: D, path: string, signal?: AbortSignal): Promise<MessageShape<D>> {
    return fromWireJson(schema, (await call('GET', path, undefined, signal)) as never);
  }
  async function post<D extends DescMessage>(path: string, schema: D, body: MessageShape<D>): Promise<Operation> {
    return fromWireJson(OperationSchema, (await call('POST', path, toWireJson(schema, body))) as never);
  }
  const change = <D extends DescMessage>(r: Ref, path: string, schema: D, body: MessageInitShape<D>) => post(one(r) + path, schema, create(schema, body));
  const all = (project: string) => `/${encodeURIComponent(project)}/installations`;
  const one = (r: Ref) => `${all(r.project)}/${encodeURIComponent(r.id)}`;
  const paged = (path: string, page: PageRequest, more: Record<string, string> = {}) => {
    const q = new URLSearchParams({ ...more, page_size: String(page.size) });
    if (page.token) q.set('page_token', page.token);
    return `${path}?${q}`;
  };

  return {
    projects: async (signal?: AbortSignal): Promise<Projects> => {
      const answer = (await call('GET', '', undefined, signal)) as Partial<Projects>;
      return {
        principal: answer.principal ?? '',
        projects: (answer.projects ?? []).map((p) => ({
          project_id: p.project_id,
          permissions: p.permissions ?? [],
          installation_grants: p.installation_grants ?? {},
        })),
      };
    },
    installations: async (project: string, uninstalled: boolean, page: PageRequest, signal?: AbortSignal): Promise<Page<Installation>> => {
      const m = await ask(ListInstallationsResponseSchema, paged(all(project), page, uninstalled ? { include_uninstalled: 'true' } : {}), signal);
      return { items: m.installations, next: m.nextPageToken };
    },
    installation: (r: Ref, signal?: AbortSignal) => ask(InstallationSchema, one(r), signal),
    status: (r: Ref, signal?: AbortSignal) => ask(InstallationStatusSchema, `${one(r)}/status`, signal),
    /** The known security problems of an installation. Starport compares it with the catalogs. */
    advisories: (r: Ref, signal?: AbortSignal) => ask(AdvisoryFeedSchema, `${one(r)}/advisories`, signal),
    operation: (r: Ref, operation: string, signal?: AbortSignal) =>
      ask(OperationSchema, `${one(r)}/operations/${encodeURIComponent(operation)}`, signal),
    revisions: async (r: Ref, page: PageRequest, signal?: AbortSignal): Promise<Page<ReleaseRevision>> => {
      const m = await ask(ListReleaseRevisionsResponseSchema, paged(`${one(r)}/revisions`, page), signal);
      return { items: m.revisions, next: m.nextPageToken };
    },
    operations: async (r: Ref, page: PageRequest, signal?: AbortSignal): Promise<Page<Operation>> => {
      const m = await ask(ListOperationsResponseSchema, paged(`${one(r)}/operations`, page), signal);
      return { items: m.operations, next: m.nextPageToken };
    },
    backups: async (r: Ref, page: PageRequest, signal?: AbortSignal): Promise<Page<DatabaseBackup>> => {
      const m = await ask(ListDatabaseBackupsResponseSchema, paged(`${one(r)}/database/backups`, page), signal);
      return { items: m.backups, next: m.nextPageToken };
    },
    jobs: async (r: Ref, page: PageRequest, signal?: AbortSignal): Promise<Page<OneShotJobRun>> => {
      const m = await ask(ListOneShotJobRunsResponseSchema, paged(`${one(r)}/jobs`, page), signal);
      return { items: m.jobRuns, next: m.nextPageToken };
    },

    /** The catalogs that the Fort approves, by its Pylon. */
    catalogSources: async (signal?: AbortSignal): Promise<CatalogSource[]> =>
      fromWireJson(ListCatalogSourcesResponseSchema, (await fetchJSON('GET', sources, undefined, signal)) as never).catalogSources,
    /** Reads a catalog where it is. It gets no credentials, and can't lead elsewhere. */
    catalog: async (address: string, signal?: AbortSignal): Promise<Catalog> => {
      const answer = await fetchJSON('GET', address, undefined, signal, { credentials: 'omit', redirect: 'error', referrerPolicy: 'no-referrer' });
      const catalog = fromWireJson(CatalogSchema, answer as never);
      if (catalog.schemaVersion !== 1) throw new APIError(502, "the catalog can't be read");
      return catalog;
    },
    /** Installs an app of a catalog. */
    install: (project: string, idempotencyKey: string, request: CreateInstallationRequest) =>
      located(post(all(project), CreateInstallationRequestSchema, { ...request, idempotencyKey })),

    /** `release` is JSON: the release, or the request with it. */
    create: async (n: NewInstallation, idempotencyKey: string, release: string) => {
      const body = Object.assign(typed(CreateInstallationRequestSchema, release, 'release'), { idempotencyKey, slug: n.slug, displayName: n.displayName });
      return located(post(all(n.project), CreateInstallationRequestSchema, body));
    },
    /** `release` is JSON: the release, or the request with it. */
    rollout: async (r: Ref, c: Change, release: string) =>
      located(post(`${one(r)}/rollouts`, RolloutRequestSchema, Object.assign(typed(RolloutRequestSchema, release, 'release'), c))),
    /** `job` is JSON: the job, or the request with it. A purpose in that request replaces `purpose`. */
    runJob: async (r: Ref, c: Change, purpose: OneShotJobPurpose, job: string) => {
      const body = Object.assign(typed(RunOneShotJobRequestSchema, job, 'job'), c);
      body.purpose ||= purpose;
      return located(post(`${one(r)}/jobs`, RunOneShotJobRequestSchema, body));
    },
    start: (r: Ref, c: Change) => change(r, '/start', StartInstallationRequestSchema, c),
    stop: (r: Ref, c: Change) => change(r, '/stop', StopInstallationRequestSchema, c),
    uninstall: (r: Ref, c: Change) => change(r, '/uninstall', UninstallInstallationRequestSchema, c),
    rollback: (r: Ref, c: Change, revisionId: string) => change(r, '/rollbacks', RollbackRequestSchema, { ...c, revisionId }),
    backUp: (r: Ref, c: Change) => change(r, '/database/backups', CreateDatabaseBackupRequestSchema, c),
    /** The new drive is as large as the one that was backed up. */
    restore: (r: Ref, c: Change, backupId: string, targetName: string) =>
      change(r, '/database/restore', RestoreDatabaseRequestSchema, { ...c, backupId, targetName }),
    rotate: (r: Ref, c: Change, credentialVersion: string) =>
      change(r, '/database/rotate-credentials', RotateDatabaseCredentialsRequestSchema, { ...c, credentialVersion }),
  };
}

function uuid(): string {
  if (crypto.randomUUID) return crypto.randomUUID();
  // Browsers leave it out of pages without HTTPS.
  const b = crypto.getRandomValues(new Uint8Array(16));
  b[6] = (b[6]! & 0x0f) | 0x40;
  b[8] = (b[8]! & 0x3f) | 0x80;
  const hex = [...b].map((v) => v.toString(16).padStart(2, '0')).join('');
  return [hex.slice(0, 8), hex.slice(8, 12), hex.slice(12, 16), hex.slice(16, 20), hex.slice(20)].join('-');
}

/**
 * The keys of one dialog. Trying the same again has the same key, so that it
 * happens once even if the first answer got lost. Something else has another.
 */
export function createKeys(): (request?: string) => string {
  const keys = new Map<string, string>();
  return (request = '') => {
    const key = keys.get(request) ?? uuid();
    keys.set(request, key);
    return key;
  };
}
