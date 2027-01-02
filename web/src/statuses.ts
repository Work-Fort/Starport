// SPDX-License-Identifier: Apache-2.0
import type { AdvisoryFeed, Installation, InstallationStatus } from '@workfort/proto';
import { createSignal } from 'solid-js';
import { APIError, type Client } from './client';
import { createQuery } from './query';

/** How many statuses are asked for together, and how often while an operation is under way. */
const AT_ONCE = 8;
export const FOLLOW = 5_000;

const nameOf = (project: string, id: string) => JSON.stringify([project, id]);

/**
 * The statuses of a list of installations, which the list itself doesn't have.
 * All are read once, and then only those with an operation under way. So are the security
 * advisories, which an operation has nothing to do with.
 */
export function createStatuses(client: Client, items: () => readonly Installation[]) {
  const [known, setKnown] = createSignal<ReadonlyMap<string, InstallationStatus>>(new Map(), { ownedWrite: true });
  let now: ReadonlyMap<string, InstallationStatus> = new Map();
  const [advised, setAdvised] = createSignal<ReadonlyMap<string, AdvisoryFeed>>(new Map(), { ownedWrite: true });
  let advice: ReadonlyMap<string, AdvisoryFeed> = new Map();
  let read = ''; // the list of which all were read
  const show = (next: ReadonlyMap<string, InstallationStatus>) => setKnown((now = next));
  const busy = (name: string) => !!now.get(name)?.currentOperationId;

  const { answer, reload } = createQuery(
    () => JSON.stringify(items().filter((i) => !i.uninstalledAt).map((i) => nameOf(i.projectId, i.installationId))),
    async (key, signal) => {
      const names = JSON.parse(key) as string[];
      const waiting = key === read ? names.filter(busy) : [...names];
      const failed: { error?: APIError } = {};
      const first = key !== read;
      setAdvised((advice = new Map([...advice].filter(([name]) => names.includes(name)))));
      show(new Map([...now].filter(([name]) => names.includes(name))));
      const work = async () => {
        for (let name = waiting.shift(); name !== undefined; name = waiting.shift()) {
          const [project, id] = JSON.parse(name) as [string, string];
          if (first) {
            try {
              const feed = await client.advisories({ project, id }, signal);
              if (signal.aborted) return;
              setAdvised((advice = new Map(advice).set(name, feed)));
            } catch (err) {
              if (signal.aborted) throw err;
              failed.error = err as APIError;
            }
          }
          try {
            const status = await client.status({ project, id }, signal);
            if (signal.aborted) return;
            show(new Map(now).set(name, status));
          } catch (err) {
            if (signal.aborted) throw err;
            failed.error = err as APIError;
          }
        }
      };
      await Promise.all(Array.from({ length: AT_ONCE }, work));
      read = key;
      return failed;
    },
    () => ([...now.keys()].some(busy) ? FOLLOW : 0),
  );
  return {
    of: (i: Installation) => known().get(nameOf(i.projectId, i.installationId)),
    /** The security advisories about one, once they are known. */
    advisories: (i: Installation) => advised().get(nameOf(i.projectId, i.installationId)),
    /** Whether all have been asked for, so that they can be counted. */
    complete: () => answer().data !== undefined,
    /** Why some are missing or old. */
    error: () => answer().data?.error,
    refresh() {
      read = '';
      reload();
    },
  };
}
