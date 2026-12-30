// SPDX-License-Identifier: Apache-2.0
import { DatabaseBackupState, DatabaseState, OperationKind, OperationState, type DatabaseBackup, type ManagedDatabase } from '@workfort/proto';
import { createSignal, For, Match, Show, Switch } from 'solid-js';
import { backup, bytes, database, moment, UNKNOWN } from './format';
import { ChangeDialog, follow, type Context } from './installation';
import { createQuery } from './query';
import { Button, createList, ListTable, Short, State } from './ui';

/** What Starport takes as the name of a drive. */
const DRIVE = /^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$/;
/** How far back to look for a restore. */
const RECENT = 200;

export function DatabaseTab(props: { of: Context }) {
  const db = () => props.of.seen.status.database;
  return (
    <Show
      when={db()}
      fallback={
        <void-empty bordered>
          <h3>No database</h3>
        </void-empty>
      }
    >
      <Managed of={props.of} db={db()!} />
    </Show>
  );
}

function Managed(props: { of: Context; db: ManagedDatabase }) {
  const of = props.of;
  const list = createList(
    () => '',
    (page, signal) => of.client.backups(of.at, page, signal),
  );
  // A restore only succeeds once Starport has read all of the restored data.
  const restored = createQuery(
    () => '',
    async (_, signal) => {
      const { items, next } = await of.client.operations(of.at, { token: '', size: RECENT }, signal);
      const last = items.find((o) => o.kind === OperationKind.DB_RESTORE && o.state === OperationState.SUCCEEDED);
      return last ? moment(last.finishedAt) : next ? UNKNOWN : 'Never';
    },
  );
  follow(of, () => {
    list.reload();
    restored.reload();
  });
  const [asking, setAsking] = createSignal<'backup' | 'rotate' | DatabaseBackup | undefined>(undefined);
  const source = () => {
    const a = asking();
    return typeof a === 'object' ? a : undefined;
  };
  const kept = () => of.seen.installation.uninstallRequested || props.db.state === DatabaseState.RETAINED;
  const close = () => setAsking(undefined);
  return (
    <void-stack gap="group">
      <void-section>
        <void-section-head>
          <h2>PostgreSQL</h2>
          <void-actions>
            <Show when={!kept() && of.may('starport:admin')}>
              <Button size="sm" onPress={() => setAsking('rotate')}>
                Rotate credentials
              </Button>
            </Show>
            <Show when={!kept() && of.may('starport:write')}>
              <Button size="sm" variant="filled" onPress={() => setAsking('backup')}>
                Create backup
              </Button>
            </Show>
          </void-actions>
        </void-section-head>
        <void-description-list justify="start">
          <dl>
            <div>
              <dt>State</dt>
              <dd>
                <State is={database(props.db.state)} />
              </dd>
            </div>
            <div>
              <dt>Major version</dt>
              <dd>{props.db.engineVersion.split('.')[0] || UNKNOWN}</dd>
            </div>
            <div>
              <dt>Storage</dt>
              <dd>{props.db.storageGib} GiB</dd>
            </div>
            <div>
              <dt>Active drive</dt>
              <dd>
                <Short value={props.db.driveRef} />
              </dd>
            </div>
            <div>
              <dt>Retained drives</dt>
              <dd>
                <Show when={props.db.retainedDriveRefs.length > 0} fallback="None">
                  <void-stack gap="tight">
                    <For each={props.db.retainedDriveRefs}>{(d) => <Short value={d} />}</For>
                  </void-stack>
                </Show>
              </dd>
            </div>
            <div>
              <dt>Credential version</dt>
              <dd>{props.db.credentialVersion || UNKNOWN}</dd>
            </div>
            <div>
              <dt>Last backup</dt>
              <dd>{moment(props.db.lastBackupAt)}</dd>
            </div>
            <div>
              <dt>Last verified restore</dt>
              <dd>{restored.answer().data ?? UNKNOWN}</dd>
            </div>
          </dl>
        </void-description-list>
      </void-section>
      <void-section>
        <void-section-head>
          <h2>Backups</h2>
        </void-section-head>
        <ListTable
          list={list}
          label="Backups"
          empty="No backups"
          head={
            <>
              <th data-stack="title">Backup</th>
              <th>State</th>
              <th>Version</th>
              <th data-align="end">Size</th>
              <th>Created</th>
              <th>Completed</th>
              <th data-stack="actions">Actions</th>
            </>
          }
        >
          {(b: DatabaseBackup) => (
            <tr>
              <td>
                <Short value={b.backupId} />
              </td>
              <td>
                <State is={backup(b.state)} />
              </td>
              <td>{b.engineVersion || UNKNOWN}</td>
              <td data-align="end">{b.state === DatabaseBackupState.COMPLETED ? bytes(b.sizeBytes) : UNKNOWN}</td>
              <td>{moment(b.createdAt)}</td>
              <td>{moment(b.completedAt)}</td>
              <td>
                <Show when={b.state === DatabaseBackupState.COMPLETED && !kept() && of.may('starport:admin')}>
                  <Button size="sm" label={`Restore ${b.backupId}`} onPress={() => setAsking(b)}>
                    Restore
                  </Button>
                </Show>
              </td>
            </tr>
          )}
        </ListTable>
      </void-section>
      <Switch>
        <Match when={asking() === 'backup'}>
          <ChangeDialog of={of} title="Create a backup?" action="Create backup" run={(c) => of.client.backUp(of.at, c)} onClose={close} />
        </Match>
        <Match when={asking() === 'rotate'}>
          <ChangeDialog
            of={of}
            title="Rotate database credentials"
            action="Rotate credentials"
            text="The database restarts, then the app connects with the new password."
            field={{ label: 'New credential version', helper: `Now: ${props.db.credentialVersion}`, valid: (v) => v !== '' && v !== props.db.credentialVersion }}
            run={(c, version) => of.client.rotate(of.at, c, version)}
            onClose={close}
          />
        </Match>
        <Match when={source()}>
          <ChangeDialog
            of={of}
            title="Restore this backup?"
            action="Restore"
            color="error"
            text={`The database returns to ${moment(source()!.createdAt)}. The current drive is kept.`}
            field={{ label: 'New drive name', helper: 'Use lowercase letters, numbers, and hyphens.', valid: (v) => DRIVE.test(v) }}
            run={(c, name) => of.client.restore(of.at, c, source()!.backupId, name)}
            onClose={close}
          />
        </Match>
      </Switch>
    </void-stack>
  );
}
