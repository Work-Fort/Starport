// SPDX-License-Identifier: Apache-2.0
// What the parts of an installation come to: how it is, and what is wrong with it.
import {
  ComponentHealth,
  DatabaseState,
  ImagePinState,
  IngressBindingState,
  InstallationDesiredState,
  InstallationLifecycleState,
  type ComponentStatus,
  type IngressBinding,
  type Installation,
  type InstallationStatus,
  type ManagedDatabase,
} from '@workfort/proto';
import { binding, database, health, lifecycle, pin, upstreamTLS, type Named } from './format';

export const UNHEALTHY: Named = { label: 'Unhealthy', color: 'error' };
export const MISSING_SECRETS: Named = { label: 'Missing secrets', color: 'error' };
export const restarts = (n: number): Named => ({ label: n === 1 ? '1 restart' : `${n} restarts`, color: 'warning' });

/** A part that people have to look at, and all that is wrong with it. */
export interface Issue {
  /** Where the overview has more about it, by the label there. */
  topic: 'State' | 'Components' | 'Database' | 'Routing' | 'Upstream TLS' | 'Image pins';
  part: string;
  is: Named[];
}

/** What needs attention. Without a status, only what the installation itself says. */
export function issues(i: Installation, status?: InstallationStatus): Issue[] {
  if (i.uninstalledAt) return [];
  const found: Issue[] = [];
  const add = (topic: Issue['topic'], part: string, ...is: Named[]) => found.push({ topic, part, is });
  const now = status ?? i;
  if (now.lifecycleState === InstallationLifecycleState.FAILED) add('State', '', lifecycle(now.lifecycleState));
  for (const c of status?.components ?? []) {
    const wrong: Named[] = [];
    if (c.health === ComponentHealth.UNHEALTHY) wrong.push(health(c.health));
    if (c.secretsMissing) wrong.push(MISSING_SECRETS);
    // Restarts alone may be long ago. They tell more about what is wrong now.
    if (wrong.length > 0 && c.restarts > 0) wrong.push(restarts(c.restarts));
    if (wrong.length > 0) add('Components', c.name, ...wrong);
  }
  const db = databaseOf(i, status);
  if (db?.state === DatabaseState.FAILED) add('Database', `PostgreSQL ${major(db)}`, database(db.state));
  // Nothing goes to an app that is meant to be stopped.
  if (now.desiredState !== InstallationDesiredState.STOPPED)
    for (const b of now.ingress) {
      const part = b.host || b.ingressSlot;
      if (b.state === IngressBindingState.MISMATCH || b.state === IngressBindingState.UNAVAILABLE) add('Routing', part, binding(b.state));
      else if (unverified(b)) add('Upstream TLS', part, upstreamTLS(b));
    }
  for (const p of status?.pins ?? []) if (p.state === ImagePinState.DRIFTED) add('Image pins', p.name, pin(p.state));
  return found;
}

const unverified = (b: IngressBinding) => b.state === IngressBindingState.BOUND && b.upstreamTlsServerName !== '' && !b.protectedHopVerified;

export const databaseOf = (i: Installation, status?: InstallationStatus): ManagedDatabase | undefined => (status ?? { database: i.managedDatabase }).database;

export const major = (db: ManagedDatabase): string => db.engineVersion.split('.')[0]!;

/** A state that is a part of a whole. */
export interface Share extends Named {
  value: number;
  max: number;
}

/** "2 of 3 healthy", in the color of the worst. */
export function healthy(components: readonly ComponentStatus[]): Share {
  const well = components.filter((c) => c.health === ComponentHealth.HEALTHY).length;
  const bad = components.some((c) => c.health === ComponentHealth.UNHEALTHY || c.secretsMissing);
  return {
    label: `${well} of ${components.length} healthy`,
    color: bad ? 'error' : well === components.length ? 'success' : 'default',
    value: well,
    max: components.length,
  };
}

export interface Counts {
  running: number;
  attention: number;
  deploying: number;
  databases: number;
  /** Of the databases, those that failed. */
  databasesFailed: number;
}

export function count(items: readonly Installation[], of: (i: Installation) => InstallationStatus | undefined): Counts {
  const n: Counts = { running: 0, attention: 0, deploying: 0, databases: 0, databasesFailed: 0 };
  for (const i of items) {
    if (i.uninstalledAt) continue;
    const status = of(i);
    if ((status ?? i).lifecycleState === InstallationLifecycleState.RUNNING) n.running++;
    if (issues(i, status).length > 0) n.attention++;
    if (status?.currentOperationId) n.deploying++;
    const db = databaseOf(i, status);
    if (!db) continue;
    n.databases++;
    if (db.state === DatabaseState.FAILED) n.databasesFailed++;
  }
  return n;
}
