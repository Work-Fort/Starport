// SPDX-License-Identifier: Apache-2.0
// The known security problems of an app.
import { For, Show } from 'solid-js';
import { INSTALLED, severity, TITLE, type Finding } from './security';
import { Notice, State } from './ui';

/** What was found, the next one below a line. */
export function Findings(props: { items: readonly Finding[] }) {
  return (
    <void-stack gap="inside">
      <For each={props.items}>
        {(f, index) => (
          <>
            <Show when={index() > 0}>
              <void-divider />
            </Show>
            <void-stack gap="tight">
              <void-cluster>
                <State is={severity(f.severity)} />
                <code>{f.name}</code>
              </void-cluster>
              <span>{f.summary}</span>
              <Show when={f.where}>
                <span data-void-type="caption">{f.where}</span>
              </Show>
              <Show when={f.todo}>
                <span>{f.todo}</span>
              </Show>
            </void-stack>
          </>
        )}
      </For>
    </void-stack>
  );
}

/** That an app in the Fort has a problem. */
export function InstalledProblem() {
  return (
    <Notice color="error" title={TITLE}>
      {INSTALLED}
    </Notice>
  );
}
