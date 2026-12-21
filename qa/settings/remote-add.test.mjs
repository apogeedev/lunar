import assert from "node:assert/strict";
import { test } from "node:test";
import { completion, directoryCompletion } from "../../cmd/lunar/web/remote-add-model.js";

test("alias completion requires a prefix and leaves an exact alias alone", () => {
  assert.equal(completion("la", ["lab", "lab-two"]), "lab");
  assert.equal(completion("lab", ["lab", "lab-two"]), "");
  assert.equal(completion("dev@host", ["lab"]), "");
  assert.equal(completion("", ["lab"]), "");
});

test("directory completion uses elapsed time from typing and a strict 200 ms cutoff", () => {
  assert.equal(directoryCompletion("~/code/my", ["my project"], 199.999), "~/code/my project");
  assert.equal(directoryCompletion("~/code/my", ["my project"], 200), "");
  assert.equal(directoryCompletion("~/code/my", ["my project"], 201), "");
  assert.equal(directoryCompletion("/code/", ["child"], 5), "/code/child");
  assert.equal(directoryCompletion("/code/", ["bad/name", "bad\nname"], 5), "");
});
