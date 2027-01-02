// SPDX-License-Identifier: Apache-2.0
// The UI keeps nothing in the browser: what has to last belongs in the
// service's database. Runs before every test file, and makes each of these
// throw. A caught error doesn't hide the access: the test fails at its end.
import { afterEach } from 'vitest';

export const BANNED = ['localStorage', 'sessionStorage', 'indexedDB', 'caches', 'cookieStore'] as const;

let attempts: string[] = [];

/** What was accessed since the last call, which then no longer fails the test. */
export function takeAttempts(): string[] {
  const taken = attempts;
  attempts = [];
  return taken;
}

function ban(on: object, name: string, shown = name) {
  const refuse = () => {
    attempts.push(shown);
    throw new Error(`${shown} is banned: the web UI keeps nothing in the browser`);
  };
  // Not enumerable: Lit's shim for Node copies all enumerable globals when it loads.
  Object.defineProperty(on, name, { configurable: true, enumerable: false, get: refuse, set: refuse });
}

// The window of jsdom isn't the global object of the tests. There is none in a test that runs in Node.
const page = typeof document === 'undefined' ? undefined : document;
for (const on of new Set<object>([globalThis, page?.defaultView ?? globalThis])) {
  for (const name of BANNED) ban(on, name);
}
if (page) ban(page, 'cookie', 'document.cookie');

afterEach(() => {
  const taken = takeAttempts();
  if (taken.length) throw new Error(`the web UI accessed browser storage: ${taken.join(', ')}`);
});
