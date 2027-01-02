// SPDX-License-Identifier: Apache-2.0
import { ComponentHealth, DatabaseState, IngressBindingState, type AdvisoryFeed, type IngressBinding, type Installation, type InstallationStatus, type ManagedDatabase } from '@workfort/proto';
import type { JSX } from '@solidjs/web';
import { createMemo, createSignal, For, Show, untrack, useContext } from 'solid-js';
import { createKeys, type APIError, type Client, type Ref } from './client';
import { on } from './events';
import { binding, database, kind, UNKNOWN, visibility, type Color } from './format';
import { Link, NavContext } from './nav';
import { mayCreate, type ProjectAccess } from './permissions';
import { createQuery } from './query';
import { LOOK, PROBLEM, serious } from './security';
import { createStatuses } from './statuses';
import { count, databaseOf, healthy, issues, major, MISSING_SECRETS, overall, restarts, UNHEALTHY, type Counts } from './summary';
import { ActionDialog, Button, Choice, isJSON, JSONText, Loading, Notice, PAGE_SIZE, Pages, Remark, State, Text, Trouble } from './ui';

/** As many as are read. The service can't search, so the search is over these. */
export const MOST = 1000;
const AT_ONCE = 4;
/** How many addresses, or drifted pins, a card has room for. */
const ROOM = 2;
/** A filter has a whole row where there is less than 30rem for all of them, as in void-toolbar on a phone. Elsewhere it is as wide as it was. */
const FILTER = 'min-inline-size: clamp(0px, (30rem - 100%) * 999, 100%)';

interface Found {
  items: Installation[];
  projects: ProjectAccess[];
  /** The projects that gave no answer. */
  missing: string[];
  /** Whether there are more than were read. */
  cut: boolean;
}

/** Reads the installations of all projects, or of one, a few projects at a time. */
export async function readAll(client: Client, project: string, uninstalled: boolean, signal: AbortSignal): Promise<Found> {
  const { projects } = await client.projects(signal);
  const waiting = projects.map((p) => p.project_id).filter((id) => !project || id === project);
  const asked = waiting.length;
  const found: Found = { items: [], projects, missing: [], cut: false };
  let last: APIError | undefined;
  const work = async () => {
    for (let id = waiting.shift(); id !== undefined; id = waiting.shift()) {
      try {
        let token = '';
        do {
          if (found.items.length >= MOST) {
            found.cut = true;
            return;
          }
          const page = await client.installations(id, uninstalled, { token, size: 200 }, signal);
          found.items.push(...page.items);
          token = page.next;
        } while (token);
      } catch (err) {
        if (signal.aborted) throw err;
        last = err as APIError;
        found.missing.push(id);
      }
    }
  };
  await Promise.all(Array.from({ length: AT_ONCE }, work));
  if (asked > 0 && found.missing.length === asked) throw last!;
  if (found.items.length > MOST) {
    found.items.length = MOST;
    found.cut = true;
  }
  found.missing.sort();
  found.items.sort((a, b) => title(a).localeCompare(title(b)) || a.projectId.localeCompare(b.projectId));
  return found;
}

const title = (i: Installation) => i.displayName || i.slug;

/** Whether every word is somewhere in what people know an installation by. */
export function matches(i: Installation, search: string): boolean {
  const text = [i.displayName, i.slug, i.projectId, i.installationId].join(' ').toLowerCase();
  return search
    .toLowerCase()
    .split(/\s+/)
    .every((word) => text.includes(word));
}

export function Installations(props: { client: Client }) {
  const nav = useContext(NavContext);
  const [project, setProject] = createSignal('');
  const [uninstalled, setUninstalled] = createSignal(false);
  const [search, setSearch] = createSignal('');
  const [page, setPage] = createSignal(1);
  const { answer, reload } = createQuery(
    () => JSON.stringify([project(), uninstalled()]),
    (key, signal) => {
      const [of, all] = JSON.parse(key) as [string, boolean];
      return readAll(props.client, of, all, signal);
    },
  );
  // Kept while another project is read, so that the choice stays there.
  let known: ProjectAccess[] = [];
  const projects = createMemo(() => (known = answer().data?.projects ?? known));
  const [creating, setCreating] = createSignal(false);
  const writable = () => projects().filter(mayCreate).map((p) => p.project_id);
  const found = createMemo(() => (answer().data?.items ?? []).filter((i) => matches(i, search())));
  const statuses = createStatuses(props.client, () => answer().data?.items ?? []);
  const counts = createMemo(() => (statuses.complete() ? count(found(), statuses.of, statuses.advisories) : undefined));
  const pages = () => Math.max(1, Math.ceil(found().length / PAGE_SIZE));
  const at = () => Math.min(page(), pages());
  const shown = createMemo(() => found().slice((at() - 1) * PAGE_SIZE, at() * PAGE_SIZE));
  const filtered = () => search() !== '' || project() !== '';
  const refresh = () => {
    reload();
    statuses.refresh();
  };
  return (
    <>
      <void-page-head stack>
        <h1>Installations</h1>
        <void-actions>
          <Button onPress={refresh}>Refresh</Button>
          <Button onPress={() => nav.go({ view: 'catalog' })}>Browse catalog</Button>
          <Show when={writable().length > 0}>
            <Button variant="filled" onPress={() => setCreating(true)}>
              New installation
            </Button>
          </Show>
        </void-actions>
      </void-page-head>
      <void-stack gap="stack">
        <Show when={(answer().data?.projects.length ?? 0) > 0}>
          <Strip counts={counts()} />
        </Show>
        <void-section gap="stack">
          <void-toolbar label="Filters">
            <void-cluster gap="inside" valign="end">
              <div style={FILTER}>
                <Choice
                  label="Project"
                  value={project()}
                  options={[{ value: '', label: 'All projects' }, ...projects().map((p) => ({ value: p.project_id, label: p.project_id }))]}
                  onChange={(id) => {
                    setPage(1);
                    setProject(id);
                  }}
                />
              </div>
              <div style={FILTER}>
                <void-field label="Search">
                  <void-input
                    type="search"
                    autocomplete="off"
                    ref={on<{ value: string }>('void-input', (d) => {
                      setPage(1);
                      setSearch(d.value.trim());
                    })}
                  />
                </void-field>
              </div>
              {/* As high as the fields, to be level with them and not with their labels. */}
              <void-switch
                style="min-block-size: var(--void-control-height)"
                prop:checked={uninstalled()}
                ref={on<{ checked: boolean }>('void-change', (d) => {
                  setPage(1);
                  setUninstalled(d.checked);
                })}
              >
                Include uninstalled
              </void-switch>
            </void-cluster>
          </void-toolbar>
          <Trouble answer={answer()} reload={refresh} />
          <Show when={!answer().error && statuses.error()}>
            <Trouble answer={{ data: true, at: 0, error: statuses.error(), loading: false }} reload={refresh} />
          </Show>
          <Show when={!answer().data && answer().loading}>
            <Loading />
          </Show>
          <Show when={answer().data}>
            <Show when={answer().data!.missing.length > 0}>
              <Notice color="warning" title="Some projects can't be shown">
                {answer().data!.missing.join(', ')}
              </Notice>
            </Show>
            <Show when={answer().data!.cut}>
              <Notice color="info" title={`Only ${MOST} installations are shown`}>
                Choose a project to see fewer.
              </Notice>
            </Show>
            <Show
              when={answer().data!.projects.length > 0}
              fallback={
                <void-empty bordered>
                  <h3>No projects</h3>
                  <p>Ask an administrator for access.</p>
                </void-empty>
              }
            >
              <Show
                when={shown().length > 0}
                fallback={
                  <void-empty bordered>
                    <h3>{filtered() ? 'No matching installations' : 'No installations yet'}</h3>
                  </void-empty>
                }
              >
                <void-card-grid style="--void-card-grid-min: 21rem">
                  <For each={shown()} keyed={(i: Installation) => i.installationId}>
                    {(i) => <AppCard client={props.client} installation={i()} status={statuses.of(i())} advisories={statuses.advisories(i())} />}
                  </For>
                </void-card-grid>
              </Show>
              <Pages label="Installations" total={pages()} page={at()} go={setPage} />
            </Show>
          </Show>
        </void-section>
      </void-stack>
      <Show when={creating()}>
        <NewDialog client={props.client} projects={writable()} project={project()} created={refresh} onClose={() => setCreating(false)} />
      </Show>
    </>
  );
}

function NewDialog(props: {
  client: Client;
  projects: string[];
  /** The one that is looked at, if any. */
  project: string;
  created: () => void;
  onClose: () => void;
}) {
  const [project, setProject] = createSignal(untrack(() => (props.projects.includes(props.project) ? props.project : props.projects[0]!)));
  const [slug, setSlug] = createSignal('');
  const [name, setName] = createSignal('');
  const [release, setRelease] = createSignal('');
  const keyFor = createKeys();
  return (
    <ActionDialog
      title="New installation"
      action="Create"
      disabled={!slug().trim() || !name().trim() || !isJSON(release())}
      run={async () => {
        const wanted = { project: project(), slug: slug().trim(), displayName: name().trim() };
        await props.client.create(wanted, keyFor(JSON.stringify([wanted, release()])), release());
        props.created();
      }}
      onClose={props.onClose}
    >
      <Choice label="Project" value={project()} options={props.projects.map((id) => ({ value: id, label: id }))} onChange={setProject} />
      <Text label="Slug" value={slug()} onInput={setSlug} required />
      <Text label="Display name" value={name()} onInput={setName} required />
      <JSONText label="Release spec (JSON)" helper="Paste an app release specification." value={release()} onInput={setRelease} />
    </ActionDialog>
  );
}

/** How everything in the list is, at a glance. */
function Strip(props: { counts: Counts | undefined }) {
  const n = () => props.counts;
  const failed = () => n()?.databasesFailed ?? 0;
  const figure = (label: string, value: number | undefined, color: Color, caption?: JSX.Element) => (
    <void-figure>
      <span data-void-type="label">
        <State is={{ label, color: value ? color : 'default' }} />
      </span>
      <span data-void-type="value">{value ?? UNKNOWN}</span>
      {caption}
    </void-figure>
  );
  return (
    <void-figures>
      {figure('Running', n()?.running, 'success')}
      {figure('Needs attention', n()?.attention, 'error')}
      {figure('Deploying', n()?.deploying, 'info')}
      {figure(
        'Databases',
        n()?.databases,
        failed() ? 'error' : 'success',
        <Show when={failed()}>
          <Quiet>{`${n()!.databases - failed()} of ${n()!.databases} healthy`}</Quiet>
        </Show>,
      )}
    </void-figures>
  );
}

/** One app. The whole card is a link to it. */
function AppCard(props: { client: Client; installation: Installation; status: InstallationStatus | undefined; advisories: AdvisoryFeed | undefined }) {
  const i = () => props.installation;
  const status = () => props.status;
  const components = () => status()?.components ?? [];
  const again = () => components().reduce((n, c) => n + c.restarts, 0);
  const wrong = () => [
    ...(components().some((c) => c.health === ComponentHealth.UNHEALTHY) ? [UNHEALTHY] : []),
    ...(components().some((c) => c.secretsMissing) ? [MISSING_SECRETS] : []),
    ...(again() > 0 ? [restarts(again())] : []),
  ];
  const found = createMemo(() => issues(i(), status()));
  const drifted = () => found().filter((f) => f.topic === 'Image pins');
  /** What to say about a route, if anything: its state, or that the hop behind it isn't verified. */
  const about = (b: IngressBinding) =>
    b.state !== IngressBindingState.BOUND ? [binding(b.state)] : (found().find((f) => f.topic === 'Upstream TLS' && f.part === (b.host || b.ingressSlot))?.is ?? []);
  // Those with something to say first, so that it isn't among the ones left out.
  const routes = createMemo(() => [...(status() ?? i()).ingress].sort((a, b) => Number(about(b).length > 0) - Number(about(a).length > 0)));
  const db = () => databaseOf(i(), status());
  return (
    <void-card padding="sm">
      <void-card-header>
        <void-card-title role="heading" aria-level="2">
          <Link to={{ view: 'installation', project: i().projectId, id: i().installationId, tab: 'overview' }}>{title(i())}</Link>
        </void-card-title>
        <State is={overall(i(), status())} />
        <void-card-description>
          {i().slug} · {i().projectId}
        </void-card-description>
      </void-card-header>
      <void-card-body>
        <void-stack gap="inside">
          <Show when={serious(props.advisories)}>
            <void-stack gap="tight">
              <State is={PROBLEM} />
              <Quiet>{LOOK}</Quiet>
            </void-stack>
          </Show>
          <void-description-list style="--void-description-list-rule-edge: none">
            <dl>
              <div>
                <dt>Routing</dt>
                <dd>
                  <Show when={routes().length > 0} fallback={<Quiet>No routes</Quiet>}>
                    <void-stack gap="tight">
                      <For each={routes().slice(0, ROOM)}>
                        {(b) => (
                          <void-cluster justify="end">
                            <span>{b.host || UNKNOWN}</span>
                            <void-badge size="sm" variant="outline">
                              {visibility(b.visibility)}
                            </void-badge>
                            <For each={about(b)}>{(is) => <State is={is} />}</For>
                          </void-cluster>
                        )}
                      </For>
                      <Show when={routes().length > ROOM}>
                        <Quiet>+{routes().length - ROOM}</Quiet>
                      </Show>
                    </void-stack>
                  </Show>
                </dd>
              </div>
              <div>
                <dt>Components</dt>
                <dd>
                  <Show when={status()} fallback={UNKNOWN}>
                    <Show when={components().length > 0} fallback={<Quiet>No components</Quiet>}>
                      <void-stack gap="tight">
                        <void-cluster justify="end">
                          <State is={healthy(components())} />
                        </void-cluster>
                        <Show when={wrong().length > 0}>
                          <void-cluster justify="end">
                            <For each={wrong()}>{(is) => <Remark is={is} />}</For>
                          </void-cluster>
                        </Show>
                      </void-stack>
                    </Show>
                  </Show>
                </dd>
              </div>
              <div>
                <dt>Database</dt>
                <dd>
                  <Show when={db()} fallback={<Quiet>No database</Quiet>}>
                    <Postgres db={db()!} />
                  </Show>
                </dd>
              </div>
              <Show when={drifted().length > 0}>
                <div>
                  <dt>Image pins</dt>
                  <dd>
                    <void-stack gap="tight">
                      <For each={drifted().slice(0, ROOM)}>
                        {(f) => (
                          <void-cluster justify="end">
                            <span>{f.part}</span>
                            <For each={f.is}>{(is) => <State is={is} />}</For>
                          </void-cluster>
                        )}
                      </For>
                      <Show when={drifted().length > ROOM}>
                        <Quiet>+{drifted().length - ROOM}</Quiet>
                      </Show>
                    </void-stack>
                  </dd>
                </div>
              </Show>
            </dl>
          </void-description-list>
          <Show when={status()?.currentOperationId}>
            <UnderWay client={props.client} at={{ project: i().projectId, id: i().installationId }} operation={status()!.currentOperationId} />
          </Show>
        </void-stack>
      </void-card-body>
    </void-card>
  );
}

function Quiet(props: { children: JSX.Element }) {
  return <span data-void-type="caption">{props.children}</span>;
}

function Postgres(props: { db: ManagedDatabase }) {
  const is = () => database(props.db.state);
  return (
    <void-cluster justify="end" gap="inside">
      <State is={{ label: `PostgreSQL ${major(props.db)} · ${props.db.storageGib} GiB`, color: is().color }} />
      <Show when={props.db.state !== DatabaseState.RUNNING}>
        <span>{is().label}</span>
      </Show>
    </void-cluster>
  );
}

/** The operation of a card, by its name once that is known. */
function UnderWay(props: { client: Client; at: Ref; operation: string }) {
  const { answer } = createQuery(
    () => props.operation,
    (id, signal) => props.client.operation(props.at, id, signal),
  );
  return (
    <void-stack gap="tight">
      <void-cluster justify="between">
        <State is={{ label: 'In progress', color: 'info' }} />
        <Show when={answer().data}>
          <Quiet>{kind(answer().data!.kind)}</Quiet>
        </Show>
      </void-cluster>
      <void-progress indeterminate size="sm" color="info" aria-label="In progress" />
    </void-stack>
  );
}
