// The records of the launcher's memory in the Mac app, which keeps them in its
// profile: see internal/desktopstate. No DOM, so it is unit tested in node.

const RETRY_MS = 5000;
const keyOf = (kind, id) => `${kind}/${id}`;

// The store of one page. `records` are those the app had when the page opened it,
// as [{ kind, id, value }]. `save({ kind, id, value })` stores one change, null
// being a deletion, and rejects if it could not. Reads answer from the page at
// once. Changes are saved one at a time, so the last one made is the one kept,
// and of those made to a record meanwhile only the latest is sent.
export function desktopRecords(records, save, { later = setTimeout, cancel = clearTimeout } = {}) {
  const values = new Map(records.map(({ kind, id, value }) => [keyOf(kind, id), { kind, id, value }]));
  const unsaved = new Map(); // key -> { kind, id, value, error? }, error being of the last attempt
  let saving = null; // a promise while changes are being saved
  let timer = null;

  async function saveAll() {
    await null; // so that `saving` is set, also if there is nothing to do
    cancel(timer);
    for (;;) {
      const change = [...unsaved.values()].find(({ error }) => !error);
      if (!change) break;
      const { kind, id, value } = change;
      try {
        await save({ kind, id, value });
        // Unless it has been changed again.
        if (unsaved.get(keyOf(kind, id)) === change) unsaved.delete(keyOf(kind, id));
      } catch (error) {
        console.warn(error);
        change.error = error;
      }
    }
    saving = null;
    if (unsaved.size) timer = later(() => retry(), RETRY_MS);
  }

  const start = () => { saving ??= saveAll(); return saving; };

  function retry() {
    for (const change of unsaved.values()) delete change.error;
    return start();
  }

  return {
    read: (kind, id) => values.get(keyOf(kind, id))?.value ?? null,
    write(kind, id, value) {
      const key = keyOf(kind, id);
      if (value) values.set(key, { kind, id, value });
      else values.delete(key);
      unsaved.set(key, { kind, id, value: value ?? null });
      start();
    },
    ids: (kind) => [...values.values()].filter((record) => record.kind === kind).map(({ id }) => id),
    // Resolves once the record, or without arguments every one, is stored as it is
    // now. Tries again what failed before, and rejects if that fails too.
    async saved(kind, id) {
      await retry();
      const failed = kind === undefined ? [...unsaved.values()] : [unsaved.get(keyOf(kind, id))];
      const error = failed.find((change) => change?.error)?.error;
      if (error) throw error;
    },
  };
}

// Why the app should not quit yet, in the words the person is shown.
export const unsavedText = (error) => error?.code === "too_large"
  ? "Some unsent text is too long to keep. Shorten it, or copy it elsewhere."
  : "Lunar couldn’t save your latest unsent text or launcher choices.";
