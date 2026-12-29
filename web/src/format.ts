// SPDX-License-Identifier: Apache-2.0
// What the service says, in words for people.
import {
  ComponentHealth,
  DatabaseBackupState,
  DatabaseState,
  ExposureVisibility,
  ImagePinPurpose,
  ImagePinState,
  ImagePinSubject,
  IngressBindingState,
  InstallationDesiredState,
  InstallationLifecycleState,
  OneShotJobPurpose,
  OneShotJobState,
  OperationKind,
  OperationState,
  type IngressBinding,
} from '@workfort/proto';

/** Shown for what isn't known, which is never the same as 0. */
export const UNKNOWN = '—';

export type Color = 'default' | 'error' | 'warning' | 'success' | 'info';

export interface Named {
  label: string;
  color: Color;
}

const is = (label: string, color: Color = 'default'): Named => ({ label, color });
/** Also for what a newer service may say. */
const named =
  <E extends number>(names: Partial<Record<E, Named>>) =>
  (value: E): Named =>
    names[value] ?? is('Unknown');

export const lifecycle = named<InstallationLifecycleState>({
  [InstallationLifecycleState.INSTALLING]: is('Installing', 'info'),
  [InstallationLifecycleState.RUNNING]: is('Running', 'success'),
  [InstallationLifecycleState.STOPPING]: is('Stopping', 'info'),
  [InstallationLifecycleState.STOPPED]: is('Stopped'),
  [InstallationLifecycleState.FAILED]: is('Failed', 'error'),
  [InstallationLifecycleState.UNINSTALLING]: is('Uninstalling', 'warning'),
  [InstallationLifecycleState.UNINSTALLED]: is('Uninstalled'),
});

export const desired = named<InstallationDesiredState>({
  [InstallationDesiredState.RUNNING]: is('Running'),
  [InstallationDesiredState.STOPPED]: is('Stopped'),
});

export const database = named<DatabaseState>({
  [DatabaseState.PROVISIONING]: is('Setting up', 'info'),
  [DatabaseState.RUNNING]: is('Running', 'success'),
  [DatabaseState.STOPPED]: is('Stopped'),
  [DatabaseState.RESTORING]: is('Restoring', 'info'),
  [DatabaseState.FAILED]: is('Failed', 'error'),
  [DatabaseState.RETAINED]: is('Retained'),
});

export const backup = named<DatabaseBackupState>({
  [DatabaseBackupState.RUNNING]: is('Running', 'info'),
  [DatabaseBackupState.COMPLETED]: is('Completed', 'success'),
  [DatabaseBackupState.FAILED]: is('Failed', 'error'),
});

export const health = named<ComponentHealth>({
  [ComponentHealth.STARTING]: is('Starting', 'info'),
  [ComponentHealth.HEALTHY]: is('Healthy', 'success'),
  [ComponentHealth.UNHEALTHY]: is('Unhealthy', 'error'),
  [ComponentHealth.DRAINING]: is('Draining', 'info'),
  [ComponentHealth.STOPPED]: is('Stopped'),
});

export const operation = named<OperationState>({
  [OperationState.PENDING]: is('Pending', 'info'),
  [OperationState.RUNNING]: is('Running', 'info'),
  [OperationState.BLOCKED]: is('Blocked', 'warning'),
  [OperationState.SUCCEEDED]: is('Succeeded', 'success'),
  [OperationState.FAILED]: is('Failed', 'error'),
});

const KINDS: Partial<Record<OperationKind, string>> = {
  [OperationKind.DEPLOY]: 'Deploy',
  [OperationKind.ROLLOUT]: 'Rollout',
  [OperationKind.ROLLBACK]: 'Rollback',
  [OperationKind.STOP]: 'Stop',
  [OperationKind.START]: 'Start',
  [OperationKind.UNINSTALL]: 'Uninstall',
  [OperationKind.DB_BACKUP]: 'Database backup',
  [OperationKind.DB_RESTORE]: 'Database restore',
  [OperationKind.DB_ROTATE_CREDENTIALS]: 'Credential rotation',
  [OperationKind.RUN_ONE_SHOT_JOB]: 'Job',
};
export const kind = (k: OperationKind): string => KINDS[k] ?? 'Operation';

export const binding = named<IngressBindingState>({
  [IngressBindingState.PENDING]: is('Pending', 'info'),
  [IngressBindingState.BOUND]: is('Bound', 'success'),
  [IngressBindingState.MISMATCH]: is('Mismatch', 'error'),
  [IngressBindingState.UNAVAILABLE]: is('Unavailable', 'warning'),
});

export const visibility = (v: ExposureVisibility): string =>
  v === ExposureVisibility.INTERNAL_PRIVATE ? 'Private' : v === ExposureVisibility.EXTERNAL_PUBLIC ? 'Public' : UNKNOWN;

/** Whether the hop from the gateway to the app is protected, as far as Starport has checked. */
export function upstreamTLS(b: IngressBinding): Named {
  if (b.protectedHopVerified) return is('Verified', 'success');
  return b.upstreamTlsServerName ? is('Not verified', 'warning') : is('Off');
}

export const pin = named<ImagePinState>({
  [ImagePinState.PENDING]: is('Pending', 'info'),
  [ImagePinState.PINNED]: is('Pinned', 'success'),
  [ImagePinState.DRIFTED]: is('Drifted', 'error'),
});

export const pinPurpose = (p: ImagePinPurpose): string =>
  p === ImagePinPurpose.DEPLOYED ? 'Deployed' : p === ImagePinPurpose.ROLLBACK ? 'Rollback' : UNKNOWN;

export const pinSubject = (s: ImagePinSubject): string =>
  ({ [ImagePinSubject.UNSPECIFIED]: UNKNOWN, [ImagePinSubject.COMPONENT]: 'Component', [ImagePinSubject.DATABASE]: 'Database', [ImagePinSubject.JOB]: 'Job' })[s] ??
  UNKNOWN;

export const job = named<OneShotJobState>({
  [OneShotJobState.PENDING]: is('Pending', 'info'),
  [OneShotJobState.RUNNING]: is('Running', 'info'),
  [OneShotJobState.SUCCEEDED]: is('Succeeded', 'success'),
  [OneShotJobState.FAILED]: is('Failed', 'error'),
  [OneShotJobState.OUTCOME_UNKNOWN]: is('Outcome unknown', 'warning'),
});

export const jobPurpose = (p: OneShotJobPurpose): string =>
  ({
    [OneShotJobPurpose.UNSPECIFIED]: UNKNOWN,
    [OneShotJobPurpose.PRE_SWITCH_MIGRATION]: 'Migration',
    [OneShotJobPurpose.AD_HOC_BOOTSTRAP]: 'Bootstrap',
    [OneShotJobPurpose.AD_HOC_MAINTENANCE]: 'Maintenance',
  })[p] ?? UNKNOWN;

const UNITS = ['B', 'KiB', 'MiB', 'GiB', 'TiB', 'PiB'];

export function bytes(n: bigint): string {
  let v = Number(n);
  let unit = 0;
  while (v >= 1024 && unit < UNITS.length - 1) {
    v /= 1024;
    unit++;
  }
  return `${unit === 0 ? v : Number(v.toFixed(v < 10 ? 2 : 1))} ${UNITS[unit]}`;
}

export function moment(at: { seconds: bigint } | undefined): string {
  if (!at) return UNKNOWN;
  return new Date(Number(at.seconds) * 1000).toLocaleString(undefined, { dateStyle: 'medium', timeStyle: 'short' });
}

/** Enough of an ID or a digest to tell it from others. */
export function short(id: string): string {
  return id.replace(/^(sha\d+:.{12}).+$/, '$1…').replace(/^([a-z]+_.{8}).{5,}$/, '$1…');
}
