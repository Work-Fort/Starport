// SPDX-License-Identifier: Apache-2.0
import type { Installation } from '@workfort/proto';
import { createMemo, createSignal, Show } from 'solid-js';
import type { APIError, Client } from './client';
import { on } from './events';
import { database, lifecycle, UNKNOWN } from './format';
import { Link } from './nav';
import type { ProjectAccess } from './permissions';
import { createQuery } from './query';
import { Button, Choice, Loading, Notice, PAGE_SIZE, Pages, State, Table, Trouble } from './ui';

/** As many as are read. The service can't search, so the search is over these. */
export const MOST = 1000;
const AT_ONCE = 4;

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
  const [project, setProject] = createSignal('');
  const [uninstalled, setUninstalled] = createSignal(false);
  const [search, setSearch] = createSignal('');
  const [page, setPage] = createSignal(1);
  // Counts the refreshes, so that the rows ask again too.
  const [round, setRound] = createSignal(0);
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
  const found = createMemo(() => (answer().data?.items ?? []).filter((i) => matches(i, search())));
  const pages = () => Math.max(1, Math.ceil(found().length / PAGE_SIZE));
  const at = () => Math.min(page(), pages());
  const shown = createMemo(() => found().slice((at() - 1) * PAGE_SIZE, at() * PAGE_SIZE));
  const filtered = () => search() !== '' || project() !== '';
  const refresh = () => {
    setRound((n) => n + 1);
    reload();
  };
  return (
    <>
      <void-page-head>
        <h1>Installations</h1>
        <void-actions>
          <Button onPress={refresh}>Refresh</Button>
        </void-actions>
      </void-page-head>
      <void-section>
        <void-toolbar label="Filters">
          <Choice
            label="Project"
            value={project()}
            options={[{ value: '', label: 'All projects' }, ...projects().map((p) => ({ value: p.project_id, label: p.project_id }))]}
            onChange={(id) => {
              setPage(1);
              setProject(id);
            }}
          />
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
          <void-field label="Include uninstalled">
            <void-switch
              prop:checked={uninstalled()}
              ref={on<{ checked: boolean }>('void-change', (d) => {
                setPage(1);
                setUninstalled(d.checked);
              })}
            />
          </void-field>
        </void-toolbar>
        <Trouble answer={answer()} reload={refresh} />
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
            <Table
              label="Installations"
              items={shown()}
              empty={filtered() ? 'No matching installations' : 'No installations yet'}
              head={
                <>
                  <th data-stack="title">Name</th>
                  <th>Project</th>
                  <th>State</th>
                  <th>Generation</th>
                  <th>Operation</th>
                  <th>Database</th>
                </>
              }
            >
              {(i: Installation) => <Row client={props.client} installation={i} round={round()} />}
            </Table>
            <Pages label="Installations" total={pages()} page={at()} go={setPage} />
          </Show>
        </Show>
      </void-section>
    </>
  );
}

function Row(props: { client: Client; installation: Installation; round: number }) {
  const i = () => props.installation;
  // The list doesn't say what is under way. Only the rows in sight ask.
  const { answer } = createQuery(
    () => String(props.round),
    async (_, signal) => (i().uninstalledAt ? undefined : props.client.status({ project: i().projectId, id: i().installationId }, signal)),
  );
  const status = () => answer().data;
  return (
    <tr>
      <td>
        <void-row-text>
          <span>
            <Link to={{ view: 'installation', project: i().projectId, id: i().installationId, tab: 'overview' }}>{title(i())}</Link>
          </span>
          <span data-void-type="caption">{i().slug}</span>
        </void-row-text>
      </td>
      <td>{i().projectId}</td>
      <td>
        <State is={lifecycle(status()?.lifecycleState ?? i().lifecycleState)} />
      </td>
      <td>
        <void-badge size="sm" variant="outline">
          {String(status()?.generation ?? i().generation)}
        </void-badge>
      </td>
      <td>
        <Show when={status()?.currentOperationId} fallback={UNKNOWN}>
          <void-badge size="sm" color="info">
            In progress
          </void-badge>
        </Show>
      </td>
      <td>
        <Show when={status()?.database ?? i().managedDatabase} fallback={UNKNOWN}>
          <State is={database((status()?.database ?? i().managedDatabase)!.state)} />
        </Show>
      </td>
    </tr>
  );
}
