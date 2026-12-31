import assert from "node:assert/strict";
import test from "node:test";
import { updateDismissal } from "../../cmd/lunar/web/desktop-update-model.js";

const start = 1_800_000_000_000;
const hours72 = 72 * 60 * 60 * 1000;

test("one saved dismissal lasts until the 72-hour boundary, including across page loads", () => {
  const values = new Map();
  const storage = () => ({
    getItem: (key) => values.get(key) ?? null,
    setItem: (key, value) => values.set(key, value),
  });
  const page = updateDismissal(storage, () => start);
  assert.equal(page.isDismissed(), false);
  page.dismiss();
  assert.equal(page.isDismissed(), true);
  assert.equal(values.size, 1);
  assert.equal(updateDismissal(storage, () => start + hours72 - 1).isDismissed(), true);
  assert.equal(updateDismissal(storage, () => start + hours72).isDismissed(), false);
});

test("missing, malformed and future timestamps do not dismiss the notice", () => {
  for (const value of [null, "", " ", "no", `${start}\n`, `${start}.1`, String(start + 1)]) {
    const page = updateDismissal(() => ({ getItem: () => value }), () => start);
    assert.equal(page.isDismissed(), false, JSON.stringify(value));
  }
});

test("a dismissal still works on the current page when storage throws", () => {
  const unavailable = () => { throw new Error("storage unavailable"); };
  for (const storage of [
    unavailable,
    () => ({ getItem: () => null, setItem: unavailable }),
    () => ({ getItem: unavailable, setItem() {} }),
  ]) {
    const page = updateDismissal(storage, () => start);
    assert.equal(page.isDismissed(), false);
    page.dismiss();
    assert.equal(page.isDismissed(), true);
    assert.equal(updateDismissal(storage, () => start).isDismissed(), false);
  }
});
