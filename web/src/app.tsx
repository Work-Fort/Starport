// SPDX-License-Identifier: Apache-2.0
import { createMemo, createSignal, onCleanup, Show } from 'solid-js';
import { CatalogView } from './shop';
import type { Client } from './client';
import { InstallationView } from './installation';
import { Installations } from './installations';
import { NavContext, type Nav } from './nav';
import { parsePlace, placeHref, type Place } from './route';

export function App(props: { client: Client; fort?: string; route?: string }) {
  const [place, setPlace] = createSignal<Place>(parsePlace(props.route), { ownedWrite: true });
  const nav: Nav = {
    go(next) {
      setPlace(next);
      window.history.pushState(null, '', nav.href(next));
    },
    href: (to) => placeHref(props.fort, to),
  };
  const home = nav.href({ view: 'installations' });
  const onPop = () => {
    const { pathname, search } = window.location;
    if (pathname === home || pathname.startsWith(`${home}/`)) setPlace(parsePlace(pathname + search));
  };
  const onDeepLink = (e: Event) => {
    const { serviceRoute, path } = (e as CustomEvent<{ serviceRoute?: string; path?: string }>).detail ?? {};
    if (serviceRoute === '/starport' && path) setPlace(parsePlace(path));
  };
  window.addEventListener('popstate', onPop);
  window.addEventListener('workfort:deep-link', onDeepLink);
  onCleanup(() => {
    window.removeEventListener('popstate', onPop);
    window.removeEventListener('workfort:deep-link', onDeepLink);
  });

  // Another installation gets a view of its own; another tab of the same one doesn't.
  const shown = createMemo(() => {
    const p = place();
    return p.view === 'installation' ? JSON.stringify([p.project, p.id]) : '';
  });
  const tab = () => {
    const p = place();
    return p.view === 'installation' ? p.tab : 'overview';
  };
  const app = () => {
    const p = place();
    return p.view === 'catalog' ? p.of : undefined;
  };
  return (
    <NavContext value={nav}>
      <void-page width="full">
        <Show
          when={shown()}
          keyed
          fallback={
            <Show when={place().view === 'catalog'} fallback={<Installations client={props.client} />}>
              <CatalogView client={props.client} of={app()} />
            </Show>
          }
        >
          {(key: string) => {
            const [project, id] = JSON.parse(key) as [string, string];
            return <InstallationView client={props.client} at={{ project, id }} tab={tab()} />;
          }}
        </Show>
      </void-page>
    </NavContext>
  );
}
