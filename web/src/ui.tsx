// SPDX-License-Identifier: Apache-2.0
// What the views share.
import type { JSX } from '@solidjs/web';
import { createMemo, createSignal, For, onCleanup, Show } from 'solid-js';
import { StarportErrorCode } from '@workfort/proto';
import { APIError, type Page, type PageRequest } from './client';
import { on } from './events';
import { short, UNKNOWN, type Color, type Named } from './format';
import { createQuery, type Answer } from './query';
import { isPaused, PAUSED, TITLE } from './security';

export type { Color };

export function Button(props: {
  onPress: () => void;
  variant?: 'outline' | 'filled' | 'ghost';
  size?: 'sm' | 'md';
  color?: Color;
  label?: string;
  disabled?: boolean;
  autofocus?: boolean;
  children: JSX.Element;
}) {
  return (
    <void-button
      variant={props.variant ?? 'outline'}
      size={props.size ?? 'md'}
      color={props.color ?? 'default'}
      aria-label={props.label}
      autofocus={props.autofocus}
      prop:disabled={props.disabled ?? false}
      ref={on('void-click', () => {
        if (!props.disabled) props.onPress();
      })}
    >
      {props.children}
    </void-button>
  );
}

/** Three dots, on a button for more. */
export function Dots() {
  return (
    <svg width="16" height="16" viewBox="0 0 24 24" fill="currentColor" aria-hidden="true">
      <circle cx="5" cy="12" r="2" />
      <circle cx="12" cy="12" r="2" />
      <circle cx="19" cy="12" r="2" />
    </svg>
  );
}

/** The menu at the end of a row of actions, for those that don't need a button of their own. */
export function More(props: { children: JSX.Element }) {
  return (
    <void-dropdown-menu align="end">
      <void-dropdown-menu-trigger>
        <void-button variant="ghost" aria-label="More actions">
          <Dots />
        </void-button>
      </void-dropdown-menu-trigger>
      <void-dropdown-menu-content>{props.children}</void-dropdown-menu-content>
    </void-dropdown-menu>
  );
}

export function MenuItem(props: { onSelect: () => void; destructive?: boolean; children: JSX.Element }) {
  return (
    <void-dropdown-menu-item destructive={props.destructive} ref={on('void-select', () => props.onSelect())}>
      {props.children}
    </void-dropdown-menu-item>
  );
}

/** A text field. `onInput` gets what is typed. */
export function Text(props: {
  label: string;
  value: string;
  onInput: (value: string) => void;
  helper?: string;
  error?: string;
  type?: 'text' | 'number' | 'date';
  required?: boolean;
}) {
  return (
    <void-field label={props.label} error={props.error} required={props.required}>
      <void-input
        type={props.type ?? 'text'}
        autocomplete="off"
        required={props.required}
        prop:value={props.value}
        ref={on<{ value: string }>('void-input', (d) => props.onInput(d.value))}
      />
      <Show when={props.helper}>
        <void-field-helper>{props.helper}</void-field-helper>
      </Show>
    </void-field>
  );
}

/** Whether text is JSON, of whatever kind. */
export function isJSON(text: string): boolean {
  try {
    JSON.parse(text);
    return true;
  } catch {
    return false;
  }
}

/** A field for JSON. It says so when what it has is something else. */
export function JSONText(props: { label: string; value: string; onInput: (value: string) => void; helper?: string }) {
  return (
    <void-field label={props.label} error={props.value.trim() && !isJSON(props.value) ? 'Enter valid JSON.' : undefined} required>
      <void-textarea
        rows={8}
        autosize
        max-rows={16}
        autocomplete="off"
        autocapitalize="off"
        spellcheck="false"
        required
        prop:value={props.value}
        ref={on<{ value: string }>('void-input', (d) => props.onInput(d.value))}
      />
      <Show when={props.helper}>
        <void-field-helper>{props.helper}</void-field-helper>
      </Show>
    </void-field>
  );
}

/** JSON to look into, closed at first. Scope brings the colors. `text` replaces the usual words. */
export function JSONDetails(props: { label: string; value: unknown; text?: string }) {
  return (
    <void-collapsible>
      <void-collapsible-trigger aria-label={props.label}>{props.text ?? 'Show details'}</void-collapsible-trigger>
      <void-collapsible-content>
        {/* Made anew for another value: what colors it may have changed what is inside. */}
        <Show when={JSON.stringify(props.value, null, 2)} keyed>
          {(json: string) => (
            <void-code language="json" wrap>
              <pre>
                <code>{json}</code>
              </pre>
            </void-code>
          )}
        </Show>
      </void-collapsible-content>
    </void-collapsible>
  );
}

export interface Option {
  value: string;
  label: string;
}

export function Choice(props: { label: string; value: string; options: readonly Option[]; onChange: (value: string) => void; helper?: string; required?: boolean }) {
  return (
    <void-field label={props.label} required={props.required}>
      <void-select>
        <select onChange={(e: Event) => props.onChange((e.currentTarget as HTMLSelectElement).value)}>
          <For each={props.options} keyed={(o: Option) => o.value}>
            {(o) => (
              <option value={o().value} selected={o().value === props.value}>
                {o().label}
              </option>
            )}
          </For>
        </select>
      </void-select>
      <Show when={props.helper}>
        <void-field-helper>{props.helper}</void-field-helper>
      </Show>
    </void-field>
  );
}

/** What went wrong, for people. */
export function problem(err: unknown): string {
  if (!(err instanceof APIError)) return err instanceof Error ? err.message : String(err);
  if (err.status === 0) return "Apps can't be reached. Try again.";
  switch (err.code) {
    case StarportErrorCode.STALE_GENERATION:
      return 'The installation changed. Close this, check it and try again.';
    case StarportErrorCode.OPERATION_IN_PROGRESS:
      return 'Another operation is still running. Try again when it ends.';
    case StarportErrorCode.PERMISSION_DENIED:
      return "You don't have permission to do this.";
    case StarportErrorCode.UNAUTHENTICATED:
      return 'Sign in again.';
    default:
      return err.message;
  }
}

/** Something small with the text that belongs to it at its side, however long that is. */
export function Beside(props: { what: JSX.Element; children: JSX.Element }) {
  return (
    <void-row style="--void-rows-rule: none; --void-rows-rule-edge: none; --void-rows-padding: 0; --void-rows-surface-hover: transparent; --void-rows-surface-active: transparent; --void-measure: none">
      {props.what}
      <void-row-text>{props.children}</void-row-text>
    </void-row>
  );
}

/**
 * A message. Warnings and errors draw a sign of their own; `icon` is for the
 * others. void-alert has no place for it, so it goes where the sign would be,
 * with the same room: the title and what is below it start under each other.
 */
export function Notice(props: { color: Color; title: string; icon?: JSX.Element; children?: JSX.Element }) {
  return (
    <void-alert color={props.color} style={props.icon ? 'padding-inline-start: calc(var(--void-container-padding) + 1.25rem + var(--void-space-3))' : undefined}>
      <void-alert-title>
        <Show when={props.icon}>
          <span style="position: absolute; inset-block-start: var(--void-space-3); inset-inline-start: var(--void-container-padding); display: grid; place-items: center; inline-size: 1.25rem; block-size: 1lh">
            {props.icon}
          </span>
        </Show>
        {props.title}
      </void-alert-title>
      <void-alert-description>{props.children}</void-alert-description>
    </void-alert>
  );
}

/** The title for an error. */
export function trouble(error: APIError | undefined): string {
  switch (error?.status) {
    case 401:
      return 'Not signed in';
    case 403:
      return 'Access denied';
    case 404:
      return 'Not found';
    default:
      return error?.unreachable ? 'Apps is unreachable' : 'Something went wrong';
  }
}

/** Why a question has no answer, or none that is new. */
export function Trouble(props: { answer: Answer<unknown>; reload: () => void; title?: string }) {
  const error = () => props.answer.error;
  return (
    <Show when={error()}>
      <void-alert color={error()?.unreachable ? 'error' : 'warning'}>
        <void-alert-title>{props.title ?? trouble(error())}</void-alert-title>
        <void-alert-description>{props.answer.data === undefined ? error()?.message : 'This may be out of date.'}</void-alert-description>
        <void-alert-actions>
          <Button size="sm" onPress={props.reload}>
            Try again
          </Button>
        </void-alert-actions>
      </void-alert>
    </Show>
  );
}

/**
 * Puts the focus in a dialog that has just opened. It looks for a place itself,
 * but components that were made together with it can't take the focus yet then.
 */
function focusIn(dialog: HTMLElement) {
  const wanted = dialog.querySelector<HTMLElement>('[autofocus]');
  if (wanted) return wanted.focus();
  const now = document.activeElement;
  if (now && now !== dialog && dialog.contains(now) && now.closest('form')) return;
  dialog.querySelector<HTMLElement>('form :is(input, select, textarea), form void-button')?.focus();
}

/** Why something can't be done yet, with all there is to do about it. */
export class Blocked extends Error {
  constructor(
    readonly title: string,
    readonly problems: string[],
  ) {
    super(problems.join(' '));
    this.name = 'Blocked';
  }
}

/** Sentences below each other. */
export function Lines(props: { items: readonly string[] }) {
  return (
    <void-stack gap="tight">
      <For each={props.items}>{(line) => <span>{line}</span>}</For>
    </void-stack>
  );
}

/**
 * A dialog that does one thing. It stays open with the reason when that fails,
 * and closes once it is done. Nothing happens when it is cancelled.
 */
export function ActionDialog(props: {
  title: string;
  action: string;
  cancel?: string;
  color?: Color;
  disabled?: boolean;
  /** The safe way out has the focus and stands out. */
  safe?: boolean;
  /** `run` says itself which fields are wrong, and not the browser one at a time. */
  checked?: boolean;
  run: () => Promise<unknown>;
  onClose: () => void;
  children: JSX.Element;
}) {
  const [busy, setBusy] = createSignal(false);
  const [error, setError] = createSignal<{ title: string; lines: string[] } | undefined>(undefined);
  let running = false;
  let gone = false;
  onCleanup(() => {
    gone = true;
  });
  const submit = async (e: Event) => {
    e.preventDefault();
    if (running || props.disabled) return;
    running = true;
    setBusy(true);
    setError(undefined);
    try {
      await props.run();
      if (!gone) props.onClose();
    } catch (err) {
      if (!gone && isPaused(err)) setError({ title: TITLE, lines: [PAUSED] });
      else if (!gone) setError(err instanceof Blocked ? { title: err.title, lines: err.problems } : { title: "That didn't work", lines: [problem(err)] });
    } finally {
      running = false;
      if (!gone) setBusy(false);
    }
  };
  return (
    <void-dialog
      prop:open={true}
      ref={[on('void-close', () => props.onClose()), on('void-open', (_, el) => requestAnimationFrame(() => focusIn(el)))]}
    >
      <form onSubmit={submit} novalidate={props.checked}>
        <void-dialog-title>{props.title}</void-dialog-title>
        <void-dialog-body>
          <void-stack gap="stack">
            {props.children}
            <Show when={error()}>
              {/* In a long dialog it is out of sight, below what is being looked at. */}
              <div ref={(el) => requestAnimationFrame(() => el.scrollIntoView?.({ block: 'nearest' }))}>
                <Notice color="error" title={error()!.title}>
                  <Lines items={error()!.lines} />
                </Notice>
              </div>
            </Show>
          </void-stack>
        </void-dialog-body>
        <void-dialog-actions>
          <Button variant={props.safe ? 'filled' : 'outline'} autofocus={props.safe} onPress={() => props.onClose()}>
            {props.cancel ?? 'Cancel'}
          </Button>
          <void-button
            type="submit"
            variant={props.safe ? 'outline' : 'filled'}
            color={props.color ?? 'default'}
            prop:disabled={busy() || (props.disabled ?? false)}
          >
            {busy() ? 'Working…' : props.action}
          </void-button>
        </void-dialog-actions>
      </form>
    </void-dialog>
  );
}

export const PAGE_SIZE = 25;

/**
 * A list that the service cuts into pages. It gives only the token of the next
 * page, so the pages known are those seen and one more.
 */
export function createList<T>(of: () => string, ask: (page: PageRequest, signal: AbortSignal) => Promise<Page<T>>, size = PAGE_SIZE) {
  const start = { of: '', page: 1, tokens: [''] };
  const [state, setState] = createSignal(start, { ownedWrite: true });
  const place = createMemo(() => (state().of === of() ? state() : { ...start, of: of() }));
  const { answer, reload } = createQuery(
    () => JSON.stringify([of(), place().tokens[place().page - 1]]),
    (key, signal) => ask({ token: (JSON.parse(key) as [string, string])[1], size }, signal),
  );
  return {
    answer,
    reload,
    page: () => place().page,
    /** How many pages there are at least. */
    pages: () => Math.max(place().tokens.length, place().page + (answer().data?.next ? 1 : 0)),
    go(page: number) {
      const now = place();
      const next = answer().data?.next;
      if (page > now.tokens.length && !next) return;
      const tokens = page > now.tokens.length ? [...now.tokens.slice(0, now.page), next!] : now.tokens;
      setState({ ...now, tokens, page: Math.min(page, tokens.length) });
    },
  };
}

export type List<T> = ReturnType<typeof createList<T>>;

export function Loading() {
  return (
    <>
      <void-skeleton aria-busy="true" />
      <void-skeleton />
      <void-skeleton />
    </>
  );
}

export function Pages(props: { label: string; total: number; page: number; go: (page: number) => void }) {
  return (
    <Show when={props.total > 1}>
      <void-pagination
        aria-label={`Pages of ${props.label.toLowerCase()}`}
        total={props.total}
        prop:value={props.page}
        ref={on<{ value: number }>('void-change', (d) => props.go(d.value))}
      />
    </Show>
  );
}

/** A table, or what to say when it has no rows. */
export function Table<T>(props: { label: string; items: readonly T[]; empty: string; head: JSX.Element; children: (item: T) => JSX.Element }) {
  return (
    <Show
      when={props.items.length > 0}
      fallback={
        <void-empty bordered size="sm">
          <h3>{props.empty}</h3>
        </void-empty>
      }
    >
      <void-table hoverable stack="" scrollable aria-label={props.label}>
        <table>
          <thead>
            <tr>{props.head}</tr>
          </thead>
          <tbody>
            <For each={props.items}>{(item) => props.children(item)}</For>
          </tbody>
        </table>
      </void-table>
    </Show>
  );
}

/** The table of a list, with its pages. */
export function ListTable<T>(props: { list: List<T>; label: string; empty: string; head: JSX.Element; children: (item: T) => JSX.Element }) {
  const data = () => props.list.answer().data;
  return (
    <void-stack>
      <Trouble answer={props.list.answer()} reload={props.list.reload} />
      <Show when={!data() && props.list.answer().loading}>
        <Loading />
      </Show>
      <Show when={data()}>
        <Table label={props.label} items={data()!.items} empty={props.empty} head={props.head}>
          {props.children}
        </Table>
        <Pages label={props.label} total={props.list.pages()} page={props.list.page()} go={props.list.go} />
      </Show>
    </void-stack>
  );
}

/** A state in words, with a dot in its color. The dot moves while something happens. */
export function State(props: { is: Named }) {
  return (
    <void-state color={props.is.color} pulse={props.is.color === 'info'}>
      {props.is.label}
    </void-state>
  );
}

/** Like State, but plain text when there is nothing to point out. */
export function Remark(props: { is: Named }) {
  return (
    <Show when={props.is.color !== 'default'} fallback={<span>{props.is.label}</span>}>
      <State is={props.is} />
    </Show>
  );
}

/** An ID or digest, cut short; the whole is its title. */
export function Short(props: { value: string }) {
  return <Show when={props.value} fallback={UNKNOWN}><code title={props.value}>{short(props.value)}</code></Show>;
}
