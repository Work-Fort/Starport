// SPDX-License-Identifier: Apache-2.0
// What the parts of an installation come to: how it is, and what is wrong with it.
import {
  ComponentHealth,
  DatabaseState,
  ImagePinState,
  IngressBindingState,
  InstallationDesiredState,
  InstallationLifecycleState,
  type AdvisoryFeed,
  type ComponentStatus,
  type IngressBinding,
  type Installation,
  type InstallationStatus,
  type ManagedDatabase,
} from '@workfort/proto';
import { binding, database, health, lifecycle, pin, upstreamTLS, type Color, type Named } from './format';
import { serious } from './security';

export const UNHEALTHY: Named = { label: 'Unhealthy', color: 'error' };
export const MISSING_SECRETS: Named = { label: 'Missing secrets', color: 'error' };
/** From how many restarts on they are trouble. One or two are normal. */
const MANY_RESTARTS = 3;
export const restartColor = (n: number): Color => (n >= MANY_RESTARTS ? 'warning' : 'default');
export const restarts = (n: number): Named => ({ label: n === 1 ? '1 restart' : `${n} restarts`, color: restartColor(n) });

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

/** The color of the worst of them. */
export const worst = (found: readonly Issue[]): Color => (found.some((f) => f.is.some((is) => is.color === 'error')) ? 'error' : 'warning');

/** How an installation is at first glance: one that needs attention doesn't look like it runs well. */
export function overall(i: Installation, status?: InstallationStatus): Named {
  const state = (status ?? i).lifecycleState;
  const found = state === InstallationLifecycleState.RUNNING ? issues(i, status) : [];
  return found.length > 0 ? { label: 'Needs attention', color: worst(found) } : lifecycle(state);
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
  /** Those that run well. A security advisory doesn't stop an app, so these may need attention too. */
  running: number;
  /** Those with something wrong, or with a serious security advisory. Small advisories are only notes. */
  attention: number;
  deploying: number;
  databases: number;
  /** Of the databases, those that failed. */
  databasesFailed: number;
}

export function count(
  items: readonly Installation[],
  of: (i: Installation) => InstallationStatus | undefined,
  advisories: (i: Installation) => AdvisoryFeed | undefined,
): Counts {
  const n: Counts = { running: 0, attention: 0, deploying: 0, databases: 0, databasesFailed: 0 };
  for (const i of items) {
    if (i.uninstalledAt) continue;
    const status = of(i);
    const troubled = issues(i, status).length > 0;
    if (troubled || serious(advisories(i))) n.attention++;
    if (!troubled && (status ?? i).lifecycleState === InstallationLifecycleState.RUNNING) n.running++;
    if (status?.currentOperationId) n.deploying++;
    const db = databaseOf(i, status);
    if (!db) continue;
    n.databases++;
    if (db.state === DatabaseState.FAILED) n.databasesFailed++;
  }
  return n;
}
