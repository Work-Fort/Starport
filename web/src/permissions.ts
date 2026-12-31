// SPDX-License-Identifier: Apache-2.0
// What the caller may do. The service checks it again: this only decides what is offered.

export type Permission = 'starport:read' | 'starport:write' | 'starport:admin' | 'starport:run_job' | 'starport:publish_external';

export interface ProjectAccess {
  project_id: string;
  /** Those on the whole project. */
  permissions: Permission[];
  /** Those on single installations, by their ID. */
  installation_grants: Record<string, Permission[]>;
}

const RANKS: Permission[] = ['starport:read', 'starport:write', 'starport:admin'];

/** Admin includes write, and write includes read. The others stand alone. */
export function includes(have: Permission, want: Permission): boolean {
  if (have === want) return true;
  const rank = RANKS.indexOf(want);
  return rank >= 0 && RANKS.indexOf(have) > rank;
}

/** Whether the caller may create installations in a project: a grant on one of them isn't enough. */
export function mayCreate(access: ProjectAccess): boolean {
  return access.permissions.some((p) => includes(p, 'starport:write'));
}

export function may(access: ProjectAccess | undefined, installation: string, want: Permission): boolean {
  if (!access) return false;
  const own = Object.hasOwn(access.installation_grants, installation) ? access.installation_grants[installation]! : [];
  return [...access.permissions, ...own].some((p) => includes(p, want));
}
