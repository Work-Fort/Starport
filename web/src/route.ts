// SPDX-License-Identifier: Apache-2.0
// The address of what is shown: only the view and what is chosen in it.

export const TABS = ['overview', 'revisions', 'operations', 'database', 'jobs'] as const;
export type Tab = (typeof TABS)[number];

/** An app, by its catalog in Pylon and its ID there. */
export interface AppRef {
  catalog: string;
  app: string;
}

export type Place =
  | { view: 'installations' }
  | { view: 'catalog'; of?: AppRef }
  | { view: 'installation'; project: string; id: string; tab: Tab };

const START: Place = { view: 'installations' };

/** Whatever isn't an address of the UI shows its start. */
export function parsePlace(route: string | undefined): Place {
  let url: URL;
  let project: string;
  let id: string;
  try {
    url = new URL(route || '/', 'http://ui');
    const shop = /^(?:\/forts\/[^/]+)?\/starport\/catalog(?:\/([^/]+)\/([^/]+))?\/?$/.exec(url.pathname);
    if (shop) return shop[1] ? { view: 'catalog', of: { catalog: decodeURIComponent(shop[1]), app: decodeURIComponent(shop[2]!) } } : { view: 'catalog' };
    const found = /^(?:\/forts\/[^/]+)?\/starport\/projects\/([^/]+)\/installations\/([^/]+)\/?$/.exec(url.pathname);
    if (!found) return START;
    project = decodeURIComponent(found[1]!);
    id = decodeURIComponent(found[2]!);
  } catch {
    return START;
  }
  const tab = url.searchParams.get('tab');
  return { view: 'installation', project, id, tab: TABS.find((t) => t === tab) ?? 'overview' };
}

export function placeHref(fort: string | undefined, place: Place): string {
  const base = `${fort ? `/forts/${encodeURIComponent(fort)}` : ''}/starport`;
  if (place.view === 'installations') return base;
  if (place.view === 'catalog') {
    return `${base}/catalog${place.of ? `/${encodeURIComponent(place.of.catalog)}/${encodeURIComponent(place.of.app)}` : ''}`;
  }
  const one = `${base}/projects/${encodeURIComponent(place.project)}/installations/${encodeURIComponent(place.id)}`;
  return place.tab === 'overview' ? one : `${one}?tab=${place.tab}`;
}
