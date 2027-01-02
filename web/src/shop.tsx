// SPDX-License-Identifier: Apache-2.0
// The apps of the catalogs that the Fort approves, and how to install one.
import { CreateInstallationRequestSchema, InstallationDesiredState, OperationState, toWireJson, type CatalogApp, type CatalogEnvVar, type InstallationStatus, type Operation } from '@workfort/proto';
import type { JSX } from '@solidjs/web';
import { createMemo, createSignal, For, Match, Show, Switch, untrack } from 'solid-js';
import {
  edition,
  fits,
  initials,
  isSecret,
  label,
  needsSecret,
  obstacles,
  open,
  optional,
  outcome,
  plain,
  plan,
  platforms,
  readCatalogs,
  tags,
  website,
  type App,
  type Inputs,
  type Outcome,
  type SecretInput,
} from './catalog';
import { APIError, createKeys, type Client, type Ref } from './client';
import { on } from './events';
import { Findings } from './findings';
import { bytes, lifecycle, operation } from './format';
import { BUSY } from './installation';
import { Link } from './nav';
import { mayCreate } from './permissions';
import { createQuery } from './query';
import type { AppRef } from './route';
import { checked, FOUND, ofScan, PAUSED, result, TITLE, WAIVED } from './security';
import { ActionDialog, Beside, Blocked, Button, Choice, Dots, JSONDetails, Lines, Loading, Notice, PAGE_SIZE, Pages, Short, State, Table, Text, Trouble } from './ui';

const REPOSITORY = "Container Images repository ID where Apps will store this app's image (for example, img_...).";
const BLOCKED = "Can't install this app yet";
/** For what the catalog leaves out. */
const NONE = 'None';

/** All catalogs, or one app. It is one view, so that the way back has the search still. */
export function CatalogView(props: { client: Client; of: AppRef | undefined }) {
  const { answer, reload } = createQuery(
    () => '',
    (_, signal) => readCatalogs(props.client, signal),
  );
  const [search, setSearch] = createSignal('');
  const [category, setCategory] = createSignal('');
  const [page, setPage] = createSignal(1);
  const data = () => answer().data;
  const one = createMemo(() => {
    const of = props.of;
    return of && data()?.apps.find((a) => a.source.id === of.catalog && a.entry.id === of.app);
  });
  const categories = createMemo(() => [...new Set((data()?.apps ?? []).map((a) => a.entry.category))].filter(Boolean).sort());
  /** The chosen category, as long as there is an app in it. */
  const only = () => (categories().includes(category()) ? category() : '');
  const found = createMemo(() => (data()?.apps ?? []).filter((a) => fits(a, search()) && (!only() || a.entry.category === only())));
  const pages = () => Math.max(1, Math.ceil(found().length / PAGE_SIZE));
  const at = () => Math.min(page(), pages());
  const shown = createMemo(() => found().slice((at() - 1) * PAGE_SIZE, at() * PAGE_SIZE));
  /** What there is to say about the catalogs themselves. */
  const about = () => (
    <>
      <Trouble answer={answer()} reload={reload} title="Something went wrong" />
      <Show when={!data() && answer().loading}>
        <Loading />
      </Show>
      <Show when={(data()?.missing.length ?? 0) > 0}>
        <Notice color="warning" title="Some catalogs can't be shown">
          {data()!
            .missing.map((s) => s.name || s.url)
            .join(', ')}
        </Notice>
      </Show>
      <For each={(data()?.sources ?? []).filter(plain)}>
        {(s) => (
          <Notice color="warning" title={s.name || s.url}>
            This catalog is read without encryption.
          </Notice>
        )}
      </For>
    </>
  );
  return (
    <Show
      when={props.of}
      fallback={
        <>
          <void-page-head>
            <void-breadcrumbs>
              <void-breadcrumbs-list>
                <void-breadcrumbs-item>
                  <Link to={{ view: 'installations' }}>Installations</Link>
                </void-breadcrumbs-item>
                <void-breadcrumbs-item aria-current="page">App catalog</void-breadcrumbs-item>
              </void-breadcrumbs-list>
            </void-breadcrumbs>
            <h1>App catalog</h1>
            <void-actions>
              <Button onPress={reload}>Refresh</Button>
            </void-actions>
          </void-page-head>
          <void-section gap="stack">
            <void-toolbar label="Filters" stretch>
              <void-input
                type="search"
                autocomplete="off"
                placeholder="Search apps"
                aria-label="Search apps"
                prop:value={search()}
                ref={on<{ value: string }>('void-input', (d) => {
                  setPage(1);
                  setSearch(d.value.trim());
                })}
              />
              <void-select aria-label="Category">
                <select
                  onChange={(e: Event) => {
                    setPage(1);
                    setCategory((e.currentTarget as HTMLSelectElement).value);
                  }}
                >
                  <option value="" selected={!only()}>
                    All categories
                  </option>
                  <For each={categories()}>
                    {(c) => (
                      <option value={c} selected={c === only()}>
                        {c}
                      </option>
                    )}
                  </For>
                </select>
              </void-select>
            </void-toolbar>
            {about()}
            <Show when={data()}>
              <Show
                when={shown().length > 0}
                fallback={
                  <void-empty bordered>
                    <h3>{data()!.sources.length > 0 ? 'No matching apps' : 'No app catalogs are configured for this Fort.'}</h3>
                  </void-empty>
                }
              >
                <void-card-grid style="--void-card-grid-min: 21rem">
                  <For each={shown()}>{(app) => <AppCard app={app} />}</For>
                </void-card-grid>
              </Show>
              <Pages label="Apps" total={pages()} page={at()} go={setPage} />
            </Show>
          </void-section>
        </>
      }
    >
      <Show
        when={one()}
        keyed
        fallback={
          <>
            <AppHead name={props.of!.app} />
            {about()}
            <Show when={data()}>
              <void-empty bordered>
                <h3>No matching apps</h3>
              </void-empty>
            </Show>
          </>
        }
      >
        {(app: App) => <AppPage client={props.client} app={app} about={about()} />}
      </Show>
    </Show>
  );
}

const Icon = (props: { entry: CatalogApp }) => <void-avatar shape="square" size="lg" src={website(props.entry.iconUrl)} initials={initials(props.entry)} aria-hidden="true" />;

/** How many tags a card has room for. */
const FEW = 2;

function Tags(props: { of: readonly string[] }) {
  return <For each={props.of}>{(t) => <void-badge variant="outline">{t}</void-badge>}</For>;
}

/** One app. All of its card is a link to it, except for the button for its tags. */
function AppCard(props: { app: App }) {
  const e = () => props.app.entry;
  return (
    <void-card>
      <void-card-header>
        <Icon entry={e()} />
        <void-card-title role="heading" aria-level="2">
          <Link to={{ view: 'catalog', of: { catalog: props.app.source.id, app: e().id } }}>{label(e())}</Link>
        </void-card-title>
        <void-card-description>{e().tagline || e().description}</void-card-description>
      </void-card-header>
      <void-card-body>
        <span data-void-type="caption">{edition(e())}</span>
      </void-card-body>
      <void-card-footer>
        <void-cluster>
          <Tags of={tags(e()).slice(0, FEW)} />
          <Show when={tags(e()).length > FEW}>
            <void-popover>
              <void-popover-trigger>
                <void-button size="sm" aria-label={`All tags of ${label(e())}`}>
                  <Dots />
                </void-button>
              </void-popover-trigger>
              <void-popover-content>
                <void-cluster>
                  <Tags of={tags(e())} />
                </void-cluster>
              </void-popover-content>
            </void-popover>
          </Show>
        </void-cluster>
      </void-card-footer>
    </void-card>
  );
}

function AppHead(props: { name: string; entry?: CatalogApp; children?: JSX.Element }) {
  const title = () => <h1 data-void-type="title">{props.name}</h1>;
  return (
    <void-page-head stack>
      <void-breadcrumbs>
        <void-breadcrumbs-list>
          <void-breadcrumbs-item>
            <Link to={{ view: 'installations' }}>Installations</Link>
          </void-breadcrumbs-item>
          <void-breadcrumbs-item>
            <Link to={{ view: 'catalog' }}>App catalog</Link>
          </void-breadcrumbs-item>
          <void-breadcrumbs-item aria-current="page">{props.name}</void-breadcrumbs-item>
        </void-breadcrumbs-list>
      </void-breadcrumbs>
      <Show when={props.entry} fallback={title()}>
        {/* Not a void-identity: that cuts a long tagline off. */}
        <Beside what={<Icon entry={props.entry!} />}>
          {title()}
          <Show when={props.entry!.tagline}>
            <p data-void-type="lede">{props.entry!.tagline}</p>
          </Show>
        </Beside>
      </Show>
      {props.children}
    </void-page-head>
  );
}

/** What was accepted: it says nothing about its end. */
interface Accepted {
  at: Ref;
  operation: string;
  name: string;
}

const yes = (v: boolean) => (v ? 'Yes' : 'No');

function AppPage(props: { client: Client; app: App; about: JSX.Element }) {
  const app = props.app; // the page is made anew for another one
  const e = app.entry;
  const { answer } = createQuery(
    () => '',
    (_, signal) => props.client.projects(signal),
  );
  const writable = createMemo(() => (answer().data?.projects ?? []).filter(mayCreate).map((p) => p.project_id));
  const [asking, setAsking] = createSignal(false);
  const [accepted, setAccepted] = createSignal<Accepted | undefined>(undefined);
  const against = obstacles(e);
  const scan = e.securityScan;
  const paused = scan?.installsPaused ?? false;
  const problems = ofScan(scan);
  const made = website(e.author?.url);
  const links = [
    { name: 'Code', to: website(e.repoUrl) },
    { name: 'Documentation', to: website(e.docsUrl) },
  ].filter((l) => l.to);
  const facts: { name: string; value: JSX.Element }[] = [
    { name: 'Security check', value: <State is={result(scan)} /> },
    { name: 'Checked', value: scan && checked(scan.scannedAt) },
    { name: 'Source', value: app.source.name || app.source.url },
    { name: 'Version', value: e.version },
    { name: 'Made by', value: e.author?.name && (made ? <Outside to={made}>{e.author.name}</Outside> : e.author.name) },
    { name: 'License', value: e.license },
    {
      name: 'Links',
      value: links.length > 0 && (
        <void-cluster justify="end">
          <For each={links}>{(l) => <Outside to={l.to!}>{l.name}</Outside>}</For>
        </void-cluster>
      ),
    },
    {
      name: 'Tags',
      value: tags(e).length > 0 && (
        <void-cluster justify="end">
          <Tags of={tags(e)} />
        </void-cluster>
      ),
    },
  ].filter((f) => f.value);
  return (
    <>
      <AppHead name={label(e)} entry={e}>
        <void-actions>
          <Show when={writable().length > 0}>
            <Button variant="filled" disabled={paused || against.length > 0} onPress={() => setAsking(true)}>
              Install
            </Button>
          </Show>
        </void-actions>
      </AppHead>
      <void-stack gap="stack">
        {props.about}
        <Show when={accepted()} keyed>
          {(a: Accepted) => <Following client={props.client} accepted={a} />}
        </Show>
        <Show when={paused}>
          <Notice color="error" title={TITLE}>
            {PAUSED}
          </Notice>
        </Show>
        <Show when={scan?.waiverDisclosure}>
          <Notice color="warning" title={WAIVED.label}>
            {scan!.waiverDisclosure}
          </Notice>
        </Show>
        <Show when={against.length > 0}>
          <Notice color="warning" title={BLOCKED}>
            <Lines items={against} />
          </Notice>
        </Show>
        <void-split ratio="2:1">
          <void-stack gap="group">
            <Show when={problems.length > 0}>
              <void-section>
                <void-section-head>
                  <h2>{FOUND}</h2>
                </void-section-head>
                <Findings items={problems} />
              </void-section>
            </Show>
            <Show when={e.description}>
              <void-section>
                <void-section-head>
                  <h2>About</h2>
                </void-section-head>
                <void-prose>
                  <p>{e.description}</p>
                </void-prose>
              </void-section>
            </Show>
            <Part
              title="Images"
              items={e.releaseArtifacts?.platforms}
              head={
                <>
                  <th>Platform</th>
                  <th>Size</th>
                  <th>Digest</th>
                </>
              }
            >
              {(p) => (
                <tr>
                  <td>{p.platform}</td>
                  <td>{bytes(p.totalSizeBytes)}</td>
                  <td>{p.platformManifestDigest ? <Short value={p.platformManifestDigest} /> : NONE}</td>
                </tr>
              )}
            </Part>
            <Part
              title="Variables"
              items={e.container?.env}
              head={
                <>
                  <th>Name</th>
                  <th>Needed</th>
                  <th>Secret</th>
                  <th>Default</th>
                  <th>About</th>
                </>
              }
            >
              {(v) => (
                <tr>
                  <td>
                    <code>{v.name}</code>
                  </td>
                  <td>{yes(isSecret(v) ? needsSecret(v) : (v.required ?? false))}</td>
                  <td>{yes(isSecret(v))}</td>
                  <td>{v.default || NONE}</td>
                  <About of={v} />
                </tr>
              )}
            </Part>
            <Part
              title="Volumes"
              items={e.container?.volumes}
              head={
                <>
                  <th>Name</th>
                  <th>Path</th>
                  <th>Kind</th>
                  <th>Needed</th>
                  <th>About</th>
                </>
              }
            >
              {(v) => (
                <tr>
                  <td>{v.name}</td>
                  <td>
                    <code>{v.mountPath}</code>
                  </td>
                  <td>{v.kind}</td>
                  <td>{yes(!optional(v))}</td>
                  <About of={v} />
                </tr>
              )}
            </Part>
          </void-stack>
          <void-card>
            <void-card-body>
              <void-description-list style="--void-description-list-rule: none; --void-description-list-rule-edge: none">
                <dl>
                  <For each={facts}>
                    {(f) => (
                      <div>
                        <dt>{f.name}</dt>
                        <dd>{f.value}</dd>
                      </div>
                    )}
                  </For>
                </dl>
              </void-description-list>
            </void-card-body>
          </void-card>
        </void-split>
      </void-stack>
      <Show when={asking()}>
        <InstallDialog client={props.client} app={app} projects={writable()} accepted={setAccepted} onClose={() => setAsking(false)} />
      </Show>
    </>
  );
}

/** What something is for. It wraps, unlike the other cells, so that the table needs no scrolling. */
const About = (props: { of: { description: string } }) => <td style="white-space: normal">{props.of.description || NONE}</td>;

/** A table with its title, if there is anything in it. */
function Part<T>(props: { title: string; items: readonly T[] | undefined; head: JSX.Element; children: (item: T) => JSX.Element }) {
  return (
    <Show when={(props.items?.length ?? 0) > 0}>
      <void-section gap="inside">
        <void-section-head>
          <h2>{props.title}</h2>
        </void-section-head>
        <Table label={props.title} items={props.items!} empty="" head={props.head}>
          {props.children}
        </Table>
      </void-section>
    </Show>
  );
}

function Outside(props: { to: string; children: JSX.Element }) {
  return (
    <a href={props.to} target="_blank" rel="noopener noreferrer">
      {props.children}
    </a>
  );
}

/** Says how an installation gets on until it is ready, or can't be any more. */
function Following(props: { client: Client; accepted: Accepted }) {
  const { at, operation: id, name } = props.accepted;
  const { answer, reload } = createQuery<{ operation: Operation; status: InstallationStatus | undefined; is: Outcome }>(
    () => '',
    async (_, signal) => {
      const o = await props.client.operation(at, id, signal);
      const status = o.state === OperationState.SUCCEEDED ? await props.client.status(at, signal) : undefined;
      return { operation: o, status, is: outcome(o, status) };
    },
    (last) => (!last || last.is === 'waiting' ? BUSY : 0),
  );
  const now = () => answer().data;
  const why = () => now()?.operation.error?.message;
  /** What it is instead of ready: the end of the operation, or what became of the app. */
  const ended = () => {
    const s = now()!.status;
    if (!s) return operation(now()!.operation.state);
    return s.desiredState === InstallationDesiredState.STOPPED ? { label: 'Stopped', color: 'default' as const } : lifecycle(s.lifecycleState);
  };
  const link = (text: string) => <Link to={{ view: 'installation', project: at.project, id: at.id, tab: 'overview' }}>{text}</Link>;
  return (
    <>
      <Trouble answer={answer()} reload={reload} />
      <Switch
        fallback={
          <Notice color="info" title="Installation started. Waiting for components to become ready." icon={<void-spinner size="sm" aria-hidden="true" />}>
            <void-stack gap="tight">
              {link('View installation')}
              <Show when={why()}>
                <span>{why()}</span>
              </Show>
            </void-stack>
          </Notice>
        }
      >
        <Match when={now()?.is === 'ready'}>
          <Notice color="success" title="Running">
            {link(name)}
          </Notice>
        </Match>
        <Match when={now()?.is === 'failed'}>
          <Notice color="error" title={ended().label}>
            <void-stack gap="tight">
              {link(name)}
              <Show when={why()}>
                <span>{why()}</span>
              </Show>
            </void-stack>
          </Notice>
        </Match>
      </Switch>
    </>
  );
}

/** What a variable is for, and that a default which only the Fort knows has to be replaced. */
function hint(v: CatalogEnvVar): string {
  if (!open(v)) return v.description;
  const about = v.description.trim();
  return `${about}${about && !/[.!?]$/.test(about) ? '.' : ''} Enter your Fort's value (replaces ${v.default}).`.trim();
}

function InstallDialog(props: { client: Client; app: App; projects: string[]; accepted: (a: Accepted) => void; onClose: () => void }) {
  const app = props.app;
  const e = app.entry;
  const declared = e.container?.env ?? [];
  const settings = declared.filter((v) => !isSecret(v));
  const secrets = declared.filter(isSecret);
  const several = platforms(e).length > 1;
  const [project, setProject] = createSignal(untrack(() => props.projects[0]!));
  const [inputs, setInputs] = createSignal<Inputs>({
    slug: e.name,
    displayName: label(e),
    repository: '',
    platform: '',
    cores: '1',
    memoryMib: '512',
    env: {},
    secrets: Object.fromEntries(secrets.map((v) => [v.name, { filename: v.name.toLowerCase(), refId: '', version: '', mode: '', uid: '', gid: '' }])),
  });
  const change = (part: Partial<Inputs>) => setInputs((now) => ({ ...now, ...part }));
  const planned = createMemo(() => plan(app, inputs()));
  const release = createMemo(() => (toWireJson(CreateInstallationRequestSchema, planned().request) as { release: unknown }).release);
  const keyFor = createKeys();

  const setVariable = (v: CatalogEnvVar, value: string) => {
    const env = { ...inputs().env, [v.name]: value };
    // An empty field without a default is one that nobody filled in.
    if (!value && !v.default) delete env[v.name];
    change({ env });
  };
  const variable = (v: CatalogEnvVar) => inputs().env[v.name] ?? (open(v) ? '' : (v.default ?? ''));
  const setSecret = (name: string, part: Partial<SecretInput>) => change({ secrets: { ...inputs().secrets, [name]: { ...inputs().secrets[name]!, ...part } } });

  const run = async () => {
    const to = project();
    const { request, problems } = planned();
    if (problems.length > 0) throw new Blocked(BLOCKED, problems);
    try {
      const o = await props.client.install(to, keyFor(JSON.stringify([to, toWireJson(CreateInstallationRequestSchema, request)])), request);
      props.accepted({ at: { project: to, id: o.installationId }, operation: o.operationId, name: request.displayName });
    } catch (err) {
      // Without a field, what is refused is the installation itself.
      if (!(err instanceof APIError) || err.status !== 403 || err.field) throw err;
      const access = (await props.client.projects().catch(() => undefined))?.projects.find((p) => p.project_id === to);
      if (!access || !mayCreate(access)) throw err;
      throw new Blocked(BLOCKED, [`The project has no free enrollment for the slug ${request.slug}. Ask an operator to add one, or choose another slug.`]);
    }
  };
  return (
    <ActionDialog title={`Install ${label(e)}`} action="Install" checked run={run} onClose={props.onClose}>
      <Choice label="Project" value={project()} options={props.projects.map((id) => ({ value: id, label: id }))} onChange={setProject} />
      <Text label="Slug" value={inputs().slug} onInput={(slug) => change({ slug })} required />
      <Text label="Display name" value={inputs().displayName} onInput={(displayName) => change({ displayName })} required />
      <Text label="Container Images repository" value={inputs().repository} onInput={(repository) => change({ repository })} helper={REPOSITORY} required />
      <Show when={several}>
        <Choice
          label="Platform"
          value={inputs().platform}
          options={[{ value: '', label: 'Choose a platform' }, ...platforms(e).map((p) => ({ value: p, label: p }))]}
          onChange={(platform) => change({ platform })}
          required
        />
      </Show>
      <For each={settings}>
        {(v) => <Text label={v.name} value={variable(v)} onInput={(value) => setVariable(v, value)} helper={hint(v)} required={(v.required ?? false) || open(v)} />}
      </For>
      <For each={secrets}>
        {(v) => {
          const s = () => inputs().secrets[v.name]!;
          const set = (part: Partial<SecretInput>) => setSecret(v.name, part);
          return (
            <void-fieldset variant="bordered">
              <fieldset>
                <legend>{v.name}</legend>
                <Text label="Secret ID" value={s().refId} onInput={(refId) => set({ refId })} helper={v.description} required={needsSecret(v)} />
                <Text label="Version" value={s().version} onInput={(version) => set({ version })} required={needsSecret(v)} />
                <More title="File options" of={v.name}>
                  <Text label="Filename" value={s().filename} onInput={(filename) => set({ filename })} />
                  <Text label="Mode" value={s().mode} onInput={(mode) => set({ mode })} />
                  <Text label="UID" value={s().uid} onInput={(uid) => set({ uid })} />
                  <Text label="GID" value={s().gid} onInput={(gid) => set({ gid })} />
                </More>
              </fieldset>
            </void-fieldset>
          );
        }}
      </For>
      <More title="Resources">
        <Text label="Cores" type="number" value={inputs().cores} onInput={(cores) => change({ cores })} />
        <Text label="Memory (MiB)" type="number" value={inputs().memoryMib} onInput={(memoryMib) => change({ memoryMib })} />
      </More>
      <JSONDetails label="Show release spec" text="Show release spec" value={release()} />
    </ActionDialog>
  );
}

/** What most people leave as it is, closed at first. */
function More(props: { title: string; of?: string; children: JSX.Element }) {
  return (
    <void-collapsible>
      <void-collapsible-trigger aria-label={props.of && `${props.of}: ${props.title}`}>{props.title}</void-collapsible-trigger>
      <void-collapsible-content>
        <void-stack gap="inside">{props.children}</void-stack>
      </void-collapsible-content>
    </void-collapsible>
  );
}
