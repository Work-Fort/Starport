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

/** Something that people have to look at, and the part that it is about. */
export interface Issue {
  part: string;
  is: Named;
}

/** What needs attention. Without a status, only what the installation itself says. */
export function issues(i: Installation, status?: InstallationStatus): Issue[] {
  if (i.uninstalledAt) return [];
  const found: Issue[] = [];
  const add = (part: string, is: Named) => found.push({ part, is });
  const now = status ?? i;
  if (now.lifecycleState === InstallationLifecycleState.FAILED) add('State', lifecycle(now.lifecycleState));
  for (const c of status?.components ?? []) {
    if (c.health === ComponentHealth.UNHEALTHY) add(c.name, health(c.health));
    if (c.secretsMissing) add(c.name, MISSING_SECRETS);
  }
  const db = databaseOf(i, status);
  if (db?.state === DatabaseState.FAILED) add('Database', database(db.state));
  // Nothing goes to an app that is meant to be stopped.
  if (now.desiredState !== InstallationDesiredState.STOPPED)
    for (const b of now.ingress) {
      const part = b.host || b.ingressSlot;
      if (b.state === IngressBindingState.MISMATCH || b.state === IngressBindingState.UNAVAILABLE) add(part, binding(b.state));
      else if (unverified(b)) add(`${part}, Upstream TLS`, upstreamTLS(b));
    }
  for (const p of status?.pins ?? []) if (p.state === ImagePinState.DRIFTED) add(p.name, pin(p.state));
  return found;
}

const unverified = (b: IngressBinding) => b.state === IngressBindingState.BOUND && b.upstreamTlsServerName !== '' && !b.protectedHopVerified;

export const databaseOf = (i: Installation, status?: InstallationStatus): ManagedDatabase | undefined => (status ?? { database: i.managedDatabase }).database;

export const major = (db: ManagedDatabase): string => db.engineVersion.split('.')[0]!;

/** "2 of 3 healthy", in the color of the worst. */
export function healthy(components: readonly ComponentStatus[]): Named {
  const well = components.filter((c) => c.health === ComponentHealth.HEALTHY).length;
  const bad = components.some((c) => c.health === ComponentHealth.UNHEALTHY || c.secretsMissing);
  return { label: `${well} of ${components.length} healthy`, color: bad ? 'error' : well === components.length ? 'success' : 'default' };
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
