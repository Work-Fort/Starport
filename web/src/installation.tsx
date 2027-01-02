// SPDX-License-Identifier: Apache-2.0
import {
  IngressBindingState,
  InstallationDesiredState,
  OperationState,
  type AdvisoryFeed,
  type ComponentStatus,
  type IngressBinding,
  type Installation,
  type InstallationStatus,
  type ManagedDatabase,
  type Operation,
  type PinStatus,
} from '@workfort/proto';
import type { JSX } from '@solidjs/web';
import { createEffect, createMemo, createSignal, For, Match, Show, Switch, untrack, useContext } from 'solid-js';
import { APIError, createKeys, type Change, type Client, type Ref } from './client';
import { DatabaseTab } from './database';
import { on } from './events';
import { Findings, InstalledProblem } from './findings';
import { binding, database, desired, health, kind, lifecycle, moment, operation, pin, pinPurpose, pinSubject, UNKNOWN, upstreamTLS, visibility } from './format';
import { Jobs, Operations, Revisions } from './history';
import { Link, NavContext } from './nav';
import { may, type Permission, type ProjectAccess } from './permissions';
import { createQuery } from './query';
import type { Tab } from './route';
import { checked, FOUND, installed, ofFeed } from './security';
import { databaseOf, healthy, issues, major, overall, restartColor, worst, type Issue } from './summary';
import { ActionDialog, Button, isJSON, JSONText, Loading, MenuItem, More, Remark, Short, State, Table, Text, Trouble } from './ui';

/** How often to look while an operation is under way, and otherwise. */
export const BUSY = 3_000;
export const IDLE = 30_000;

export interface Seen {
  installation: Installation;
  status: InstallationStatus;
  /** The security advisories about it. Undefined if they can't be read. */
  advisories: AdvisoryFeed | undefined;
  access: ProjectAccess | undefined;
  /** What is under way. */
  open: Operation | undefined;
  /** What was under way when this view looked before, and has ended. */
  ended: Operation | undefined;
}

/** What the tabs get. */
export interface Context {
  client: Client;
  at: Ref;
  seen: Seen;
  /** Changes when something may have been added to the lists. */
  version: string;
  may: (want: Permission) => boolean;
  /** Called once a change was accepted. */
  changed: () => void;
}

export function InstallationView(props: { client: Client; at: Ref; tab: Tab }) {
  const nav = useContext(NavContext);
  const at = props.at; // the view is made anew for another one
  let watched = '';
  let ended: Operation | undefined;
  const { answer, reload } = createQuery<Seen>(
    () => '',
    async (_, signal) => {
      const [installation, status, all, advisories] = await Promise.all([
        props.client.installation(at, signal),
        props.client.status(at, signal),
        props.client.projects(signal),
        props.client.advisories(at, signal).catch(() => undefined), // the rest is worth showing without them
      ]);
      const now = status.currentOperationId;
      if (watched && watched !== now) ended = await props.client.operation(at, watched, signal);
      const open = now ? await props.client.operation(at, now, signal) : undefined;
      if (open) ended = undefined;
      watched = now;
      return { installation, status, advisories, access: all.projects.find((p) => p.project_id === at.project), open, ended };
    },
    (seen) => (seen?.open ? BUSY : IDLE),
  );
  const [asking, setAsking] = createSignal<'start' | 'stop' | 'uninstall' | undefined>(undefined);
  const seen = () => answer().data!;
  const i = () => seen().installation;
  const status = () => seen().status;
  const advisories = () => seen().advisories;
  const check = () => (advisories() && !i().uninstalledAt ? installed(advisories()!) : undefined);
  const allowed = (want: Permission) => may(answer().data?.access, at.id, want);
  const version = createMemo(() => {
    const s = answer().data;
    return s ? [s.status.generation, s.open?.operationId, s.open?.state, s.ended?.operationId].join(' ') : '';
  });
  const context: Context = {
    client: props.client,
    at,
    get seen() {
      return seen();
    },
    get version() {
      return version();
    },
    may: allowed,
    changed: reload,
  };
  const leaving = () => i().uninstallRequested || i().uninstalledAt !== undefined;
  const name = () => i().displayName || i().slug;
  return (
    <>
      <void-page-head>
        <void-breadcrumbs>
          <void-breadcrumbs-list>
            <void-breadcrumbs-item>
              <Link to={{ view: 'installations' }}>Installations</Link>
            </void-breadcrumbs-item>
            <void-breadcrumbs-item>{at.project}</void-breadcrumbs-item>
            <void-breadcrumbs-item aria-current="page">{answer().data ? name() : at.id}</void-breadcrumbs-item>
          </void-breadcrumbs-list>
        </void-breadcrumbs>
        <h1>{answer().data ? name() : at.id}</h1>
        <Show when={answer().data}>
          <void-description-list layout="grid" columns="4">
            <dl>
              <div>
                <dt>State</dt>
                <dd>
                  <State is={overall(i(), status())} />
                </dd>
              </div>
              <Show when={desired(status().desiredState).label !== lifecycle(status().lifecycleState).label}>
                <div>
                  <dt>Desired state</dt>
                  <dd>{desired(status().desiredState).label}</dd>
                </div>
              </Show>
              <div>
                <dt>Active revision</dt>
                <dd>
                  <Short value={i().activeRevisionId} />
                </dd>
              </div>
              <Show when={check()}>
                <div>
                  <dt>Security check</dt>
                  <dd>
                    <State is={check()!} />
                  </dd>
                </div>
              </Show>
              <Show when={check() && checked(advisories()!.generatedAt)}>
                <div>
                  <dt>Checked</dt>
                  <dd>{checked(advisories()!.generatedAt)}</dd>
                </div>
              </Show>
            </dl>
          </void-description-list>
        </Show>
        <void-actions>
          <Show when={answer().data && !leaving()}>
            <Show when={allowed('starport:write')}>
              <Show
                when={status().desiredState === InstallationDesiredState.STOPPED}
                fallback={<Button onPress={() => setAsking('stop')}>Stop</Button>}
              >
                <Button variant="filled" onPress={() => setAsking('start')}>
                  Start
                </Button>
              </Show>
            </Show>
          </Show>
          <More>
            <MenuItem onSelect={reload}>Refresh</MenuItem>
            <Show when={answer().data && !leaving() && allowed('starport:admin')}>
              <void-dropdown-menu-separator />
              <MenuItem destructive onSelect={() => setAsking('uninstall')}>
                Uninstall
              </MenuItem>
            </Show>
          </More>
        </void-actions>
      </void-page-head>
      <Trouble answer={answer()} reload={reload} />
      <Show when={!answer().data && answer().loading}>
        <Loading />
      </Show>
      <Show when={answer().data}>
        <Show when={(advisories()?.advisories.length ?? 0) > 0}>
          <InstalledProblem />
        </Show>
        <Progress seen={seen()} />
        <void-tabs
          variant="underline"
          prop:value={props.tab}
          ref={on<{ value: string }>('void-change', (d) => nav.go({ view: 'installation', ...at, tab: d.value as Tab }))}
        >
          <void-tabs-list>
            <void-tabs-trigger value="overview">Overview</void-tabs-trigger>
            <void-tabs-trigger value="revisions">Revisions</void-tabs-trigger>
            <void-tabs-trigger value="operations">Operations</void-tabs-trigger>
            <void-tabs-trigger value="database">Database</void-tabs-trigger>
            <void-tabs-trigger value="jobs">Jobs</void-tabs-trigger>
          </void-tabs-list>
          <void-tabs-content value="overview">
            <Show when={props.tab === 'overview'}>
              <Overview installation={i()} status={status()} advisories={advisories()} manage={() => nav.go({ view: 'installation', ...at, tab: 'database' })} />
            </Show>
          </void-tabs-content>
          <void-tabs-content value="revisions">
            <Show when={props.tab === 'revisions'}>
              <Revisions of={context} />
            </Show>
          </void-tabs-content>
          <void-tabs-content value="operations">
            <Show when={props.tab === 'operations'}>
              <Operations of={context} />
            </Show>
          </void-tabs-content>
          <void-tabs-content value="database">
            <Show when={props.tab === 'database'}>
              <DatabaseTab of={context} />
            </Show>
          </void-tabs-content>
          <void-tabs-content value="jobs">
            <Show when={props.tab === 'jobs'}>
              <Jobs of={context} />
            </Show>
          </void-tabs-content>
        </void-tabs>
        <Switch>
          <Match when={asking() === 'start'}>
            <ChangeDialog
              of={context}
              title={`Start ${name()}?`}
              action="Start"
              run={(c) => props.client.start(at, c)}
              onClose={() => setAsking(undefined)}
            />
          </Match>
          <Match when={asking() === 'stop'}>
            <ChangeDialog
              of={context}
              title={`Stop ${name()}?`}
              action="Stop"
              color="error"
              text="Traffic stops until you start it again."
              run={(c) => props.client.stop(at, c)}
              onClose={() => setAsking(undefined)}
            />
          </Match>
          <Match when={asking() === 'uninstall'}>
            <ChangeDialog
              of={context}
              title={`Uninstall ${name()}?`}
              action="Uninstall"
              color="error"
              text="This removes the app. Its database is kept."
              field={{ label: `Type ${i().slug} to confirm`, valid: (v) => v === i().slug }}
              run={(c) => props.client.uninstall(at, c)}
              onClose={() => setAsking(undefined)}
            />
          </Match>
        </Switch>
      </Show>
    </>
  );
}

/** Asks before a change. It is for the generation that was shown when it opened. */
export function ChangeDialog(props: {
  of: Context;
  title: string;
  action: string;
  color?: 'default' | 'error';
  text?: string;
  /** Something to type first. `run` gets it. */
  field?: { label: string; helper?: string; valid: (value: string) => boolean } | { label: string; helper?: string; json: true };
  /** More to choose, shown before the field, and what is chosen there. */
  children?: JSX.Element;
  chosen?: string;
  run: (change: Change, value: string) => Promise<unknown>;
  onClose: () => void;
}) {
  const [value, setValue] = createSignal('');
  const expectedGeneration = untrack(() => props.of.seen.status.generation);
  const keyFor = createKeys();
  const typed = () => value().trim();
  const ready = () => !props.field || ('json' in props.field ? isJSON(typed()) : props.field.valid(typed()));
  return (
    <ActionDialog
      title={props.title}
      action={props.action}
      color={props.color}
      disabled={!ready()}
      run={async () => {
        try {
          await props.run({ idempotencyKey: keyFor(JSON.stringify([props.chosen, typed()])), expectedGeneration }, typed());
        } catch (err) {
          // What is shown may be old. The dialog stays, and says why.
          if (err instanceof APIError && err.status === 409) props.of.changed();
          throw err;
        }
        props.of.changed();
      }}
      onClose={props.onClose}
    >
      <Show when={props.text}>
        <p>{props.text}</p>
      </Show>
      {props.children}
      <Show when={props.field}>
        <Show
          when={'json' in props.field!}
          fallback={<Text label={props.field!.label} helper={props.field!.helper} value={value()} onInput={setValue} required />}
        >
          <JSONText label={props.field!.label} helper={props.field!.helper} value={value()} onInput={setValue} />
        </Show>
      </Show>
    </ActionDialog>
  );
}

/** What is under way, or how it ended while this was open. */
function Progress(props: { seen: Seen }) {
  const open = () => props.seen.open;
  const ended = () => props.seen.ended;
  const failed = () => ended()?.state === OperationState.FAILED;
  return (
    <Switch>
      <Match when={open()}>
        <void-alert color={open()!.state === OperationState.BLOCKED ? 'warning' : 'info'}>
          <void-alert-title>
            {kind(open()!.kind)}: {operation(open()!.state).label.toLowerCase()}
          </void-alert-title>
          <void-alert-description>
            <void-stack gap="tight">
              <span>{open()!.error?.message || `Started ${moment(open()!.createdAt)}`}</span>
              <void-progress indeterminate size="sm" aria-label="Operation in progress" />
            </void-stack>
          </void-alert-description>
        </void-alert>
      </Match>
      <Match when={ended()}>
        <void-alert color={failed() ? 'error' : 'success'}>
          <void-alert-title>
            {kind(ended()!.kind)}: {operation(ended()!.state).label.toLowerCase()}
          </void-alert-title>
          <void-alert-description>{ended()!.error?.message || `Finished ${moment(ended()!.finishedAt)}`}</void-alert-description>
        </void-alert>
      </Match>
    </Switch>
  );
}

/** What is wrong, part by part. The head of the page already has the state. */
function Attention(props: { found: readonly Issue[] }) {
  return (
    <Part title={<void-state color={worst(props.found)}>Needs attention</void-state>}>
      <void-description-list layout="grid" columns="4">
        <dl>
          <For each={props.found}>
            {(f) => (
              <div>
                <dt>{f.topic}</dt>
                <dd>
                  <void-stack gap="tight">
                    <strong>{f.part}</strong>
                    <For each={f.is}>{(is) => <Remark is={is} />}</For>
                  </void-stack>
                </dd>
              </div>
            )}
          </For>
        </dl>
      </void-description-list>
    </Part>
  );
}

/** How the app is. What only matters when something is looked into is closed at first. */
function Overview(props: { installation: Installation; status: InstallationStatus; advisories: AdvisoryFeed | undefined; manage: () => void }) {
  const db = () => databaseOf(props.installation, props.status);
  const found = () => issues(props.installation, props.status).filter((f) => f.topic !== 'State');
  const app = (
    <void-stack gap="stack">
      <Show when={(props.advisories?.advisories.length ?? 0) > 0}>
        <Part title={FOUND}>
          <Findings items={ofFeed(props.advisories!)} />
        </Part>
      </Show>
      <Show when={found().length > 0}>
        <Attention found={found()} />
      </Show>
      <Routing ingress={props.status.ingress} />
      <Components components={props.status.components} />
    </void-stack>
  );
  return (
    <void-stack gap="stack">
      <Show when={db()} fallback={app}>
        {/* As far apart as the cards below each other. */}
        <void-split ratio="2:1" style="--void-gap-group: var(--void-gap-stack)">
          {app}
          <DatabaseCard db={db()!} manage={props.manage} />
        </void-split>
      </Show>
      <void-collapsible>
        <void-collapsible-trigger>Technical details</void-collapsible-trigger>
        <void-collapsible-content>
          <void-stack gap="stack">
            <void-description-list>
              <dl>
                <div>
                  <dt>Generation (observed / desired)</dt>
                  <dd>
                    {String(props.status.observedGeneration)} / {String(props.status.generation)}
                  </dd>
                </div>
              </dl>
            </void-description-list>
            <void-section>
              <void-section-head>
                <h2>Image pins</h2>
              </void-section-head>
              <Table
                label="Image pins"
                items={props.status.pins}
                empty="No image pins"
                head={
                  <>
                    <th data-stack="title">Name</th>
                    <th>Type</th>
                    <th>Purpose</th>
                    <th>State</th>
                    <th>Image</th>
                    <th>Pin</th>
                    <th>Kept until</th>
                  </>
                }
              >
                {(p: PinStatus) => (
                  <tr>
                    <td>{p.name}</td>
                    <td>{pinSubject(p.subject)}</td>
                    <td>{pinPurpose(p.purpose)}</td>
                    <td>
                      <State is={pin(p.state)} />
                    </td>
                    <td>
                      <void-row-text>
                        <span>{p.image?.factoryRepositoryId || UNKNOWN}</span>
                        <span data-void-type="caption">
                          <Short value={p.image?.digest ?? ''} />
                        </span>
                      </void-row-text>
                    </td>
                    <td>{p.pinName || UNKNOWN}</td>
                    <td>{moment(p.keepUntil)}</td>
                  </tr>
                )}
              </Table>
            </void-section>
          </void-stack>
        </void-collapsible-content>
      </void-collapsible>
    </void-stack>
  );
}

function Routing(props: { ingress: readonly IngressBinding[] }) {
  return (
    <Part title="Routing">
      <Show
        when={props.ingress.length > 0}
        fallback={
          <void-empty size="sm">
            <h3>No routes configured</h3>
          </void-empty>
        }
      >
        <Each items={props.ingress}>
          {(b) => (
            <>
              <void-cluster justify="between">
                <Show when={b.host && b.state === IngressBindingState.BOUND} fallback={<strong>{b.host || b.ingressSlot}</strong>}>
                  {/* Starport doesn't know the scheme: it is that of this page. */}
                  <a href={`//${b.host}`} target="_blank" rel="noreferrer">
                    <strong>{b.host}</strong>
                  </a>
                </Show>
                <State is={binding(b.state)} />
              </void-cluster>
              <void-description-list layout="grid" columns="4">
                <dl>
                  <div>
                    <dt>Visibility</dt>
                    <dd>{visibility(b.visibility)}</dd>
                  </div>
                  <div>
                    <dt>Target</dt>
                    <dd>
                      {b.frontComponent}:{b.frontPort}
                    </dd>
                  </div>
                  <div>
                    <dt>Upstream TLS</dt>
                    <dd>
                      <void-row-text>
                        <span>
                          <State is={upstreamTLS(b)} />
                        </span>
                        <Show when={b.upstreamTlsServerName}>
                          <span data-void-type="caption">
                            {b.upstreamTlsServerName}
                            {b.upstreamTlsInternalCaConfigured ? ' (internal CA)' : ''}
                          </span>
                        </Show>
                      </void-row-text>
                    </dd>
                  </div>
                  <div>
                    <dt>Checked</dt>
                    <dd>{moment(b.verifiedAt)}</dd>
                  </div>
                </dl>
              </void-description-list>
            </>
          )}
        </Each>
      </Show>
    </Part>
  );
}

function Components(props: { components: readonly ComponentStatus[] }) {
  return (
    <Part title="Components" end={props.components.length > 0 ? <State is={healthy(props.components)} /> : undefined}>
      <Show
        when={props.components.length > 0}
        fallback={
          <void-empty size="sm">
            <h3>No components</h3>
          </void-empty>
        }
      >
        <Each items={props.components}>
          {(c) => (
            <>
              <strong>{c.name}</strong>
              <void-description-list layout="grid" columns="4">
                <dl>
                  <div>
                    <dt>Health</dt>
                    <dd>
                      <State is={health(c.health)} />
                    </dd>
                  </div>
                  <div>
                    <dt>Restarts</dt>
                    <dd>
                      <Remark is={{ label: String(c.restarts), color: restartColor(c.restarts) }} />
                    </dd>
                  </div>
                  <div>
                    <dt>Secrets</dt>
                    <dd>
                      <Show when={c.secretsMissing} fallback="OK">
                        <State is={{ label: 'Missing', color: 'error' }} />
                      </Show>
                    </dd>
                  </div>
                  <div>
                    <dt>Revision</dt>
                    <dd>
                      <Short value={c.revisionId} />
                    </dd>
                  </div>
                </dl>
              </void-description-list>
            </>
          )}
        </Each>
      </Show>
    </Part>
  );
}

function DatabaseCard(props: { db: ManagedDatabase; manage: () => void }) {
  return (
    <Part
      title="Database"
      end={<State is={database(props.db.state)} />}
      foot={
        <Button size="sm" onPress={props.manage}>
          Manage database
        </Button>
      }
    >
      <void-description-list style="--void-description-list-rule-edge: none">
        <dl>
          <div>
            <dt>Version</dt>
            <dd>PostgreSQL {major(props.db)}</dd>
          </div>
          <div>
            <dt>Storage</dt>
            <dd>{props.db.storageGib} GiB</dd>
          </div>
          <div>
            <dt>Last backup</dt>
            <dd>{moment(props.db.lastBackupAt)}</dd>
          </div>
        </dl>
      </void-description-list>
    </Part>
  );
}

/** A card of the overview. */
function Part(props: { title: JSX.Element; end?: JSX.Element; foot?: JSX.Element; children: JSX.Element }) {
  return (
    <void-card>
      <void-card-header>
        <void-card-title role="heading" aria-level="2">
          {props.title}
        </void-card-title>
        {props.end}
      </void-card-header>
      <void-card-body>{props.children}</void-card-body>
      <Show when={props.foot}>
        <void-card-footer>{props.foot}</void-card-footer>
      </Show>
    </void-card>
  );
}

/** Things below each other in a card, with a line between them. */
function Each<T>(props: { items: readonly T[]; children: (item: T) => JSX.Element }) {
  return (
    <void-stack gap="inside">
      <For each={props.items}>
        {(item, index) => (
          <>
            <Show when={index() > 0}>
              <void-divider />
            </Show>
            <void-stack gap="tight">{props.children(item)}</void-stack>
          </>
        )}
      </For>
    </void-stack>
  );
}

/** Reads a list again when something may have been added to it. */
export function follow(of: Context, reload: () => void): void {
  let first = true;
  createEffect(
    () => of.version,
    () => {
      if (!first) reload();
      first = false;
    },
  );
}
