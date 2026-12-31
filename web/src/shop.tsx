// SPDX-License-Identifier: Apache-2.0
// The apps of the catalogs that the Fort approves, and how to install one.
import { CreateInstallationRequestSchema, InstallationDesiredState, OperationState, toWireJson, type CatalogEnvVar, type InstallationStatus, type Operation } from '@workfort/proto';
import type { JSX } from '@solidjs/web';
import { createMemo, createSignal, For, Match, Show, Switch, untrack } from 'solid-js';
import {
  fits,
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
  type App,
  type Inputs,
  type Outcome,
  type SecretInput,
} from './catalog';
import { APIError, createKeys, type Client, type Ref } from './client';
import { on } from './events';
import { bytes, lifecycle, operation, UNKNOWN } from './format';
import { BUSY } from './installation';
import { Link } from './nav';
import { mayCreate } from './permissions';
import { createQuery } from './query';
import type { AppRef } from './route';
import { ActionDialog, Blocked, Button, Choice, JSONDetails, Lines, Loading, Notice, PAGE_SIZE, Pages, Short, Table, Text, Trouble } from './ui';

const BLOCKED = "Can't install this app yet";

/** All catalogs, or one app. It is one view, so that the way back has the search still. */
export function CatalogView(props: { client: Client; of: AppRef | undefined }) {
  const { answer, reload } = createQuery(
    () => '',
    (_, signal) => readCatalogs(props.client, signal),
  );
  const [search, setSearch] = createSignal('');
  const [page, setPage] = createSignal(1);
  const data = () => answer().data;
  const one = createMemo(() => {
    const of = props.of;
    return of && data()?.apps.find((a) => a.source.id === of.catalog && a.entry.id === of.app);
  });
  const found = createMemo(() => (data()?.apps ?? []).filter((a) => fits(a, search())));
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
            <void-toolbar label="Filters">
              <void-field label="Search apps">
                <void-input
                  type="search"
                  autocomplete="off"
                  placeholder="Search apps"
                  prop:value={search()}
                  ref={on<{ value: string }>('void-input', (d) => {
                    setPage(1);
                    setSearch(d.value.trim());
                  })}
                />
              </void-field>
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
                  <For each={shown()}>{(app) => <AppCard app={app} from={data()!.sources.length > 1} />}</For>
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

/** One app. The whole card is a link to it. */
function AppCard(props: { app: App; from: boolean }) {
  const e = () => props.app.entry;
  return (
    <void-card padding="sm">
      <void-card-header>
        <void-card-title role="heading" aria-level="2">
          <Link to={{ view: 'catalog', of: { catalog: props.app.source.id, app: e().id } }}>{label(e())}</Link>
        </void-card-title>
        <void-card-description>
          {[e().version, e().category, ...(props.from ? [props.app.source.name] : [])].filter(Boolean).join(' · ')}
        </void-card-description>
      </void-card-header>
      <void-card-body>{e().tagline}</void-card-body>
    </void-card>
  );
}

function AppHead(props: { name: string; tagline?: string; children?: JSX.Element }) {
  return (
    <void-page-head>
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
      <h1>{props.name}</h1>
      <Show when={props.tagline}>
        <p>{props.tagline}</p>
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
  const facts = [
    { name: 'Version', value: e.version },
    { name: 'Category', value: e.category },
    { name: 'Author', value: e.author?.name },
    { name: 'License', value: e.license },
    { name: 'Catalog', value: app.source.name || app.source.url },
    { name: 'Source', value: website(e.repoUrl), link: true },
    { name: 'Docs', value: website(e.docsUrl), link: true },
  ].filter((f) => f.value);
  return (
    <>
      <AppHead name={label(e)} tagline={e.tagline}>
        <void-actions>
          <Show when={writable().length > 0}>
            <Button variant="filled" disabled={against.length > 0} onPress={() => setAsking(true)}>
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
        <Show when={against.length > 0}>
          <Notice color="warning" title={BLOCKED}>
            <Lines items={against} />
          </Notice>
        </Show>
        <Show when={e.description && e.description !== e.tagline}>
          <void-prose>
            <p>{e.description}</p>
          </void-prose>
        </Show>
        <void-description-list layout="grid" columns="4">
          <dl>
            <For each={facts}>
              {(f) => (
                <div>
                  <dt>{f.name}</dt>
                  <dd>{f.link ? <Outside to={f.value!} /> : f.value}</dd>
                </div>
              )}
            </For>
          </dl>
        </void-description-list>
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
              <td>
                <Short value={p.platformManifestDigest} />
              </td>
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
              <td>{v.default || UNKNOWN}</td>
              <td>{v.description || UNKNOWN}</td>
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
              <td>{v.description || UNKNOWN}</td>
            </tr>
          )}
        </Part>
      </void-stack>
      <Show when={asking()}>
        <InstallDialog client={props.client} app={app} projects={writable()} accepted={setAccepted} onClose={() => setAsking(false)} />
      </Show>
    </>
  );
}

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

/** An address that a catalog gives, if it is one of a website. */
const website = (address: string | undefined) => (/^https?:\/\//i.test(address ?? '') ? address : undefined);

function Outside(props: { to: string }) {
  return (
    <a href={props.to} target="_blank" rel="noopener noreferrer">
      {props.to.replace(/^https?:\/\//i, '')}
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
  const link = () => <Link to={{ view: 'installation', project: at.project, id: at.id, tab: 'overview' }}>{name}</Link>;
  return (
    <>
      <Trouble answer={answer()} reload={reload} />
      <Switch
        fallback={
          <Notice color="info" title="Installation started. Waiting for components to become ready.">
            <void-stack gap="tight">
              {link()}
              <Show when={why()}>
                <span>{why()}</span>
              </Show>
              <void-progress indeterminate size="sm" color="info" aria-label="In progress" />
            </void-stack>
          </Notice>
        }
      >
        <Match when={now()?.is === 'ready'}>
          <Notice color="success" title="Running">
            {link()}
          </Notice>
        </Match>
        <Match when={now()?.is === 'failed'}>
          <Notice color="error" title={ended().label}>
            <void-stack gap="tight">
              {link()}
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
      <Text label="Factory repository" value={inputs().repository} onInput={(repository) => change({ repository })} required />
      <Show when={several}>
        <Choice
          label="Platform"
          value={inputs().platform}
          options={[{ value: '', label: '' }, ...platforms(e).map((p) => ({ value: p, label: p }))]}
          onChange={(platform) => change({ platform })}
          required
        />
      </Show>
      <For each={settings}>
        {(v) => <Text label={v.name} value={variable(v)} onInput={(value) => setVariable(v, value)} helper={v.description} required={(v.required ?? false) || open(v)} />}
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
                <More name={v.name}>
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
      <More name={label(e)}>
        <Text label="Cores" type="number" value={inputs().cores} onInput={(cores) => change({ cores })} />
        <Text label="Memory (MiB)" type="number" value={inputs().memoryMib} onInput={(memoryMib) => change({ memoryMib })} />
      </More>
      <JSONDetails label="Show release spec" text="Show release spec" value={release()} />
    </ActionDialog>
  );
}

/** What most people leave as it is, closed at first. */
function More(props: { name: string; children: JSX.Element }) {
  return (
    <void-collapsible>
      <void-collapsible-trigger aria-label={`${props.name}: More details`}>More details</void-collapsible-trigger>
      <void-collapsible-content>
        <void-stack gap="inside">{props.children}</void-stack>
      </void-collapsible-content>
    </void-collapsible>
  );
}
