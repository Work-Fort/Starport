// SPDX-License-Identifier: Apache-2.0
// The lists of what happened to an installation.
import { fromWireJson, ReleaseRevisionSchema, ReleaseSpecSchema, toWireJson, OneShotJobPurpose, type OneShotJobRun, type Operation, type ReleaseRevision } from '@workfort/proto';
import { createSignal, Show } from 'solid-js';
import { job, jobPurpose, kind, moment, operation, UNKNOWN } from './format';
import { ChangeDialog, follow, type Context } from './installation';
import { Button, Choice, createList, JSONDetails, ListTable, Short, State } from './ui';

/** Whether the installation can still be changed, by those who may. */
const changeable = (of: Context) => !of.seen.installation.uninstallRequested && of.seen.installation.uninstalledAt === undefined;

/** The release of a revision, as it can be deployed again. */
const release = (r: ReleaseRevision) => toWireJson(ReleaseSpecSchema, fromWireJson(ReleaseSpecSchema, toWireJson(ReleaseRevisionSchema, r)));

export function Revisions(props: { of: Context }) {
  const of = props.of;
  const list = createList(
    () => '',
    (page, signal) => of.client.revisions(of.at, page, signal),
  );
  follow(of, list.reload);
  const [back, setBack] = createSignal<ReleaseRevision | undefined>(undefined);
  const active = (r: ReleaseRevision) => r.revisionId === of.seen.installation.activeRevisionId;
  const [deploying, setDeploying] = createSignal(false);
  const offered = () => of.may('starport:write') && changeable(of);
  return (
    <void-stack>
      <Show when={offered()}>
        <void-actions justify="end">
          <Button size="sm" variant="filled" onPress={() => setDeploying(true)}>
            Deploy revision
          </Button>
        </void-actions>
      </Show>
      <ListTable
        list={list}
        label="Revisions"
        empty="No revisions"
        head={
          <>
            <th data-stack="title">Revision</th>
            <th>ID</th>
            <th>Components</th>
            <th>Created</th>
            <th>Created by</th>
            <th data-stack="actions">Actions</th>
          </>
        }
      >
        {(r: ReleaseRevision) => (
          <>
            <tr>
              <td>{String(r.sequence)}</td>
              <td>
                <Short value={r.revisionId} />
              </td>
              <td>{r.components.map((c) => c.name).join(', ') || UNKNOWN}</td>
              <td>{moment(r.createdAt)}</td>
              <td>{r.createdBy?.id || UNKNOWN}</td>
              <td>
                <Show
                  when={active(r)}
                  fallback={
                    <Show when={offered()}>
                      <Button size="sm" label={`Roll back to revision ${r.sequence}`} onPress={() => setBack(r)}>
                        Roll back
                      </Button>
                    </Show>
                  }
                >
                  <void-badge size="sm" color="success">
                    Active
                  </void-badge>
                </Show>
              </td>
            </tr>
            <tr>
              <td colspan={6}>
                <JSONDetails label={`Show details of revision ${r.sequence}`} value={release(r)} />
              </td>
            </tr>
          </>
        )}
      </ListTable>
      <Show when={back()}>
        <ChangeDialog
          of={of}
          title={`Roll back to revision ${back()!.sequence}?`}
          action="Roll back"
          run={(c) => of.client.rollback(of.at, c, back()!.revisionId)}
          onClose={() => setBack(undefined)}
        />
      </Show>
      <Show when={deploying()}>
        <ChangeDialog
          of={of}
          title="Deploy revision"
          action="Deploy"
          field={{ label: 'Release spec (JSON)', helper: 'Starts a rolling update for this installation.', json: true }}
          run={(c, json) => of.client.rollout(of.at, c, json)}
          onClose={() => setDeploying(false)}
        />
      </Show>
    </void-stack>
  );
}

export function Operations(props: { of: Context }) {
  const of = props.of;
  const list = createList(
    () => '',
    (page, signal) => of.client.operations(of.at, page, signal),
  );
  follow(of, list.reload);
  return (
    <ListTable
      list={list}
      label="Operations"
      empty="No operations"
      head={
        <>
          <th data-stack="title">Operation</th>
          <th>State</th>
          <th>ID</th>
          <th>Started</th>
          <th>Finished</th>
          <th>Error</th>
        </>
      }
    >
      {(o: Operation) => (
        <tr>
          <td>{kind(o.kind)}</td>
          <td>
            <State is={operation(o.state)} />
          </td>
          <td>
            <Short value={o.operationId} />
          </td>
          <td>{moment(o.createdAt)}</td>
          <td>{moment(o.finishedAt)}</td>
          <td>{o.error?.message || UNKNOWN}</td>
        </tr>
      )}
    </ListTable>
  );
}

/** What people may run a job for. Only a rollout runs a migration. */
const PURPOSES = [
  { value: String(OneShotJobPurpose.AD_HOC_MAINTENANCE), label: 'Maintenance' },
  { value: String(OneShotJobPurpose.AD_HOC_BOOTSTRAP), label: 'Bootstrap' },
];

export function Jobs(props: { of: Context }) {
  const of = props.of;
  const list = createList(
    () => '',
    (page, signal) => of.client.jobs(of.at, page, signal),
  );
  follow(of, list.reload);
  const [running, setRunning] = createSignal(false);
  const [purpose, setPurpose] = createSignal(OneShotJobPurpose.AD_HOC_MAINTENANCE);
  // A permission of its own: write and admin don't include it.
  const offered = () => of.may('starport:run_job') && changeable(of);
  const ask = () => {
    setPurpose(OneShotJobPurpose.AD_HOC_MAINTENANCE);
    setRunning(true);
  };
  return (
    <void-stack>
      <Show when={offered()}>
        <void-actions justify="end">
          <Button size="sm" variant="filled" onPress={ask}>
            Run job
          </Button>
        </void-actions>
      </Show>
      <ListTable
        list={list}
        label="Jobs"
        empty="No jobs"
        head={
          <>
            <th data-stack="title">Job</th>
            <th>Purpose</th>
            <th>State</th>
            <th data-align="end">Exit code</th>
            <th>Started</th>
            <th>Finished</th>
            <th>Detail</th>
          </>
        }
      >
        {(r: OneShotJobRun) => (
          <tr>
            <td>
              <void-row-text>
                <span>{r.spec?.name || UNKNOWN}</span>
                <span data-void-type="caption">
                  <Short value={r.jobRunId} />
                </span>
              </void-row-text>
            </td>
            <td>{jobPurpose(r.purpose)}</td>
            <td>
              <State is={job(r.state)} />
            </td>
            <td data-align="end">{r.exitCode ?? UNKNOWN}</td>
            <td>{moment(r.startedAt)}</td>
            <td>{moment(r.finishedAt)}</td>
            <td>{r.error?.message || UNKNOWN}</td>
          </tr>
        )}
      </ListTable>
      <Show when={running()}>
        <ChangeDialog
          of={of}
          title="Run one-shot job"
          action="Run job"
          field={{ label: 'Job spec (JSON)', helper: "Runs once using this installation's configuration.", json: true }}
          chosen={String(purpose())}
          run={(c, json) => of.client.runJob(of.at, c, purpose(), json)}
          onClose={() => setRunning(false)}
        >
          <Choice label="Purpose" value={String(purpose())} options={PURPOSES} onChange={(v) => setPurpose(Number(v))} />
        </ChangeDialog>
      </Show>
    </void-stack>
  );
}
