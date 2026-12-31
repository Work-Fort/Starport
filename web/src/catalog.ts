// SPDX-License-Identifier: Apache-2.0
// Apps in a catalog, and what it takes to install one. The rules are those of
// `starport install` (internal/infra/apiclient/install.go).
import { create } from '@bufbuild/protobuf';
import {
  ComponentHealth,
  ComponentRole,
  CreateInstallationRequestSchema,
  InstallationDesiredState,
  InstallationLifecycleState,
  OperationState,
  PortProtocol,
  type Catalog,
  type CatalogApp,
  type CatalogEnvVar,
  type CatalogSource,
  type CatalogVolume,
  type CreateInstallationRequest,
  type InstallationStatus,
  type Operation,
} from '@workfort/proto';
import type { Client } from './client';

/** Where components get their secret files. */
const SECRETS = '/run/nexus/secrets/';
/** The health path of an app that names none. */
const HEALTH = '/ui/health';
const PORT = 'http';
const DIGEST = /^sha256:[0-9a-f]{64}$/;
/** What an installer has to fill in. Starport replaces nothing. */
const PLACEHOLDER = /\$\{WORKFORT_[A-Z0-9_]*\}/;

export interface App {
  source: CatalogSource;
  entry: CatalogApp;
}

export interface Catalogs {
  sources: CatalogSource[];
  apps: App[];
  /** The catalogs that can't be read. */
  missing: CatalogSource[];
}

/** Whether a catalog may be read from an address: the same ones that Pylon takes. */
export function readable(address: string): boolean {
  try {
    const u = new URL(address);
    return (u.protocol === 'https:' || u.protocol === 'http:') && !u.username && !u.password;
  } catch {
    return false;
  }
}

/** Whether a catalog is read without encryption. */
export const plain = (s: CatalogSource): boolean => readable(s.url) && new URL(s.url).protocol === 'http:';

/** Reads all catalogs that the Fort approves. There is no other, and no default. */
export async function readCatalogs(client: Client, signal: AbortSignal): Promise<Catalogs> {
  const sources = await client.catalogSources(signal);
  const read = await Promise.all(
    sources.map(async (s): Promise<Catalog | undefined> => {
      try {
        return readable(s.url) ? await client.catalog(s.url, signal) : undefined;
      } catch (err) {
        if (signal.aborted) throw err;
        return undefined;
      }
    }),
  );
  const apps = sources.flatMap((source, n) => (read[n]?.apps ?? []).map((entry) => ({ source, entry })));
  apps.sort((a, b) => label(a.entry).localeCompare(label(b.entry)));
  return { sources, apps, missing: sources.filter((_, n) => !read[n]) };
}

export const label = (e: CatalogApp): string => e.label || e.name || e.id;

/** What stands for an app without an icon. */
export const initials = (e: CatalogApp): string =>
  label(e)
    .split(/[\s_-]+/)
    .filter(Boolean)
    .slice(0, 2)
    .map((word) => [...word][0]!.toUpperCase())
    .join('');

/** The category of an app, then its tags, each once. */
export const tags = (e: CatalogApp): string[] => [...new Set([e.category, ...e.tags])].filter(Boolean);

/** The version of an app and who made it. */
export const edition = (e: CatalogApp): string => [e.version && `v${e.version.replace(/^v/i, '')}`, e.author?.name && `by ${e.author.name}`].filter(Boolean).join(' ');

/** An address that a catalog gives, if it is one of a website. */
export const website = (address: string | undefined): string | undefined => (/^https?:\/\//i.test(address ?? '') ? address : undefined);

/** Whether an app has every word of a search somewhere. */
export function fits({ entry: e }: App, search: string): boolean {
  const all = [e.id, e.name, e.label, e.tagline, e.description, e.category, e.author?.name ?? '', ...e.tags].join('\n').toLowerCase();
  return search
    .toLowerCase()
    .split(/\s+/)
    .every((word) => all.includes(word));
}

/** A value that an installer should generate is a key, whether or not the catalog says so. */
export const isSecret = (v: CatalogEnvVar): boolean => (v.secret ?? false) || !!v.generate;

/** Whether the app can't do without a secret. */
export const needsSecret = (v: CatalogEnvVar): boolean => (v.required ?? false) || !!v.generate || !!v.default;

/** Whether the default of a variable is something that only the Fort knows. */
export const open = (v: CatalogEnvVar): boolean => PLACEHOLDER.test(v.default ?? '');

/** A directory of the host is needed unless the catalog says otherwise, and data always is. */
export const optional = (v: CatalogVolume): boolean => v.kind === 'bind' && v.required === false;

/** A version of a secret, as a file that stands for a variable. All as it was typed. */
export interface SecretInput {
  filename: string;
  refId: string;
  version: string;
  /** Octal. */
  mode: string;
  uid: string;
  gid: string;
}

export interface Inputs {
  slug: string;
  displayName: string;
  /** The ID of the repository in Factory that the image goes to. */
  repository: string;
  /** May be empty if the catalog delivers only one. */
  platform: string;
  cores: string;
  memoryMib: string;
  /** Only the variables that somebody changed. */
  env: Record<string, string>;
  secrets: Record<string, SecretInput>;
}

export const platforms = (e: CatalogApp): string[] => e.releaseArtifacts?.platforms.map((p) => p.platform) ?? [];

/** Why an app can't be installed whatever one enters. */
export function obstacles(e: CatalogApp): string[] {
  const out: string[] = [];
  const port = e.container?.port ?? 0;
  if (!DIGEST.test(e.entryDigest ?? '')) out.push("The catalog gives the entry no digest, so it can't be pinned.");
  if (!e.releaseArtifacts?.releaseId || platforms(e).length === 0) out.push('The catalog delivers no image of this app.');
  for (const v of e.container?.volumes ?? []) {
    if (optional(v)) continue;
    out.push(
      v.kind === 'bind'
        ? `The app needs a directory of the host at ${v.mountPath} (volume ${v.name}), which Starport can't give it.`
        : `The app needs a volume at ${v.mountPath} (volume ${v.name}), which Starport can't give it yet.`,
    );
  }
  if (port < 1 || port > 65535) out.push('The catalog has no valid port for the app.');
  return out;
}

/** A whole number as it was typed, or undefined. */
function whole(text: string, base = 10): number | undefined {
  const typed = text.trim();
  const n = (base === 8 ? /^[0-7]+$/ : /^\d+$/).test(typed) ? parseInt(typed, base) : NaN;
  return n <= 0xffffffff ? n : undefined;
}

/**
 * Makes the request that installs an app. Nothing is guessed: what is missing is
 * a problem, and with any the request is only there to be looked at.
 */
export function plan({ source, entry: e }: App, given: Inputs): { request: CreateInstallationRequest; problems: string[] } {
  const problems = obstacles(e);
  const need = (name: string) => problems.push(`${name} is needed.`);
  const [slug, displayName, repository] = [given.slug.trim(), given.displayName.trim(), given.repository.trim()];
  if (!slug) need('Slug');
  if (!displayName) need('Display name');
  if (!repository) need('Factory repository');

  const release = e.releaseArtifacts;
  const names = platforms(e);
  const platform = given.platform || (names.length === 1 ? names[0]! : '');
  const image = release?.platforms.find((p) => p.platform === platform);
  const digest = image?.platformManifestDigest ?? '';
  if (names.length > 0 && !image) need('Platform');
  if (image && (!DIGEST.test(digest) || digest === release?.sourceIndexDigest)) {
    problems.push(`The catalog doesn't pin the image for ${platform} to a digest of its own.`);
  }

  const env: Record<string, string> = {};
  const secretFiles: { filename: string; refId: string; version: string; mode: number; uid: number; gid: number }[] = [];
  const declared = e.container?.env ?? [];
  for (const v of declared.filter((d) => !isSecret(d))) {
    const set = Object.hasOwn(given.env, v.name);
    const value = set ? given.env[v.name]! : (v.default ?? '');
    if (!set && open(v)) problems.push(`${v.name} is needed: its default is ${v.default}, which only the Fort knows.`);
    else if (v.required && !value) need(v.name);
    else if (set || v.default !== undefined) env[v.name] = value;
  }
  // After the others: the path of a file counts more than a default.
  for (const v of declared.filter(isSecret)) {
    const s = given.secrets[v.name];
    const [refId, version, filename] = [s?.refId.trim() ?? '', s?.version.trim() ?? '', s?.filename.trim() ?? ''];
    if (!s || (!refId && !version)) {
      if (needsSecret(v)) problems.push(`The app needs the secret ${v.name}.`);
      continue;
    }
    for (const [name, value] of Object.entries({ Filename: filename, 'Secret ID': refId, Version: version })) {
      if (!value) need(`${v.name}: ${name}`);
    }
    const [mode, uid, gid] = [whole(s.mode || '0', 8), whole(s.uid || '0'), whole(s.gid || '0')];
    for (const [name, value] of Object.entries({ Mode: mode, UID: uid, GID: gid })) {
      if (value === undefined) problems.push(`${v.name}: ${name} isn't a number.`);
    }
    if (Object.hasOwn(given.env, `${v.name}_FILE`)) problems.push(`${v.name}_FILE is set twice.`);
    env[`${v.name}_FILE`] = SECRETS + filename;
    secretFiles.push({ filename, refId, version, mode: mode ?? 0, uid: uid ?? 0, gid: gid ?? 0 });
  }

  const cores = whole(given.cores) ?? 0;
  const memoryMib = whole(given.memoryMib) ?? 0;
  if (cores < 1 || cores > 0x7fffffff) need('Cores');
  if (memoryMib < 1 || memoryMib > 0x7fffffff) need('Memory (MiB)');

  const at = { catalogId: source.id, entryId: e.id, entryDigest: e.entryDigest ?? '' };
  const request = create(CreateInstallationRequestSchema, {
    slug,
    displayName,
    release: {
      components: [
        {
          name: e.name,
          role: ComponentRole.FRONT,
          image: { factoryRepositoryId: repository, digest },
          ports: [{ name: PORT, port: e.container?.port ?? 0, protocol: PortProtocol.HTTP, publishable: true }],
          readiness: { portName: PORT, path: e.container?.healthPath || HEALTH },
          resources: { cores: Math.min(cores, 0x7fffffff), memoryMib: Math.min(memoryMib, 0x7fffffff) },
          env,
          secretFiles,
        },
      ],
      catalogSource: { ...at, entryVersion: e.version },
    },
    artifactImports: [
      {
        ...at,
        releaseId: release?.releaseId ?? '',
        platform,
        platformManifestDigest: digest,
        targetImageRepoId: repository,
        sourceIndexDigest: release?.sourceIndexDigest,
      },
    ],
  });
  return { request, problems };
}

export type Outcome = 'waiting' | 'ready' | 'failed';

/**
 * How an installation gets on that was accepted. It is ready once the operation
 * has succeeded and all components are healthy, and not before.
 */
export function outcome(o: Operation, s: InstallationStatus | undefined): Outcome {
  if (o.state === OperationState.FAILED) return 'failed';
  if (o.state !== OperationState.SUCCEEDED || !s) return 'waiting';
  if (s.desiredState === InstallationDesiredState.STOPPED || s.lifecycleState === InstallationLifecycleState.FAILED) return 'failed';
  // Those that drain are of the revision before.
  const now = s.components.filter((c) => c.health !== ComponentHealth.DRAINING);
  const healthy = now.length > 0 && now.every((c) => c.health === ComponentHealth.HEALTHY);
  return healthy && s.lifecycleState === InstallationLifecycleState.RUNNING ? 'ready' : 'waiting';
}
