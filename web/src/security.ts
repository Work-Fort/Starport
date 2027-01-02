// SPDX-License-Identifier: Apache-2.0
// What a security check says about an app. The words are approved as they are: the command
// line has the same ones (internal/infra/apiclient/security.go).
import { SecurityScanSeverity, StarportErrorCode, type AdvisoryFeed, type CatalogSecurityScan } from '@workfort/proto';
import { APIError } from './client';
import type { Named } from './format';

export const PROBLEM: Named = { label: 'Problem found', color: 'error' };
const NOTES: Named = { label: 'Passed with notes', color: 'success' };
const OLD: Named = { label: 'Check is out of date', color: 'default' };
export const WAIVED: Named = { label: 'Allowed with a known problem', color: 'warning' };
export const UNCHECKED: Named = { label: 'Not checked yet', color: 'default' };
/** A newer Armory may say something else, which is no result. */
const RESULTS: Record<string, Named> = {
  passed: { label: 'Passed', color: 'success' },
  advisories: NOTES,
  failed: PROBLEM,
  stale: OLD,
  outdated: OLD,
  inconclusive: { label: 'Check did not finish', color: 'default' },
};

export const TITLE = 'A serious problem was found in this version';
export const PAUSED = 'Installing is paused until the problem is fixed.';
export const INSTALLED = "It is in your Fort. Nothing was removed or turned off there, so please take a look. New people can't install it until the problem is fixed.";
export const FOUND = 'What the security check found';
export const LOOK = 'Nothing was removed, please take a look.';

/** The result for an app in a catalog. Only what is known to have passed did. */
export function result(scan: CatalogSecurityScan | undefined): Named {
  if (!scan) return UNCHECKED;
  if (scan.installsPaused) return PROBLEM;
  if (scan.waived) return WAIVED;
  return Object.hasOwn(RESULTS, scan.status) ? RESULTS[scan.status]! : UNCHECKED;
}

/**
 * The result for an installation, by the advisories about it. Without a time it isn't known
 * whether there are any. That there are none is no promise, so then there is nothing to say.
 */
export function installed(feed: AdvisoryFeed): Named | undefined {
  if (serious(feed)) return PROBLEM;
  if (feed.advisories.length > 0) return NOTES;
  return feed.generatedAt ? undefined : UNCHECKED;
}

/** One that isn't known is never small. */
const small = (s: SecurityScanSeverity) => s === SecurityScanSeverity.MEDIUM || s === SecurityScanSeverity.LOW || s === SecurityScanSeverity.INFO;

/** Whether a serious advisory is about an installation. Small ones are only notes. */
export const serious = (feed: AdvisoryFeed | undefined): boolean => feed?.advisories.some((a) => !small(a.severity)) ?? false;

export function severity(s: SecurityScanSeverity): Named {
  return small(s) ? { label: 'Small', color: 'warning' } : { label: 'Serious', color: 'error' };
}

/** Whether Starport refused a request because the catalog pauses new installs. */
export const isPaused = (err: unknown): boolean =>
  err instanceof APIError && err.code === StarportErrorCode.PERMISSION_DENIED && (err.field?.endsWith('.entry_digest') ?? false);

/** A time of a catalog, which is text. Empty if it isn't one. */
export function checked(at: string): string {
  const time = new Date(at);
  return Number.isNaN(time.getTime()) ? '' : time.toLocaleString(undefined, { dateStyle: 'medium', timeStyle: 'short' });
}

/** A problem, all of it as plain text: it comes from a catalog. */
export interface Finding {
  name: string;
  severity: SecurityScanSeverity;
  summary: string;
  where?: string;
  todo?: string;
}

export const ofScan = (scan: CatalogSecurityScan | undefined): Finding[] => {
  const found = (scan?.findings ?? []).map((f) => ({
    name: f.code,
    severity: f.severity,
    summary: f.summary,
    where: [f.component, f.location].filter(Boolean).join(' · '),
    todo: f.remediation,
  }));
  if (found.length > 0 || !scan?.advisorySummary) return found;
  return [{ name: scan.advisoryId ?? '', severity: SecurityScanSeverity.CRITICAL, summary: scan.advisorySummary }];
};

export const ofFeed = (feed: AdvisoryFeed): Finding[] =>
  feed.advisories.map((a) => ({ name: a.advisoryId, severity: a.severity, summary: a.summary, todo: a.fixedVersion && `Update to ${a.fixedVersion}.` }));
