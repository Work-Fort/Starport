// SPDX-License-Identifier: Apache-2.0
// The lists of what happened to an installation.
import type { OneShotJobRun, Operation, ReleaseRevision } from '@workfort/proto';
import { createSignal, Show } from 'solid-js';
import { job, jobPurpose, kind, moment, operation, UNKNOWN } from './format';
import { ChangeDialog, follow, type Context } from './installation';
import { Button, createList, ListTable, Short, State } from './ui';

export function Revisions(props: { of: Context }) {
  const of = props.of;
  const list = createList(
    () => '',
    (page, signal) => of.client.revisions(of.at, page, signal),
  );
  follow(of, list.reload);
  const [back, setBack] = createSignal<ReleaseRevision | undefined>(undefined);
  const active = (r: ReleaseRevision) => r.revisionId === of.seen.installation.activeRevisionId;
  const offered = () => of.may('starport:write') && !of.seen.installation.uninstallRequested;
  return (
    <>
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
    </>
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

export function Jobs(props: { of: Context }) {
  const of = props.of;
  const list = createList(
    () => '',
    (page, signal) => of.client.jobs(of.at, page, signal),
  );
  follow(of, list.reload);
  return (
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
  );
}
