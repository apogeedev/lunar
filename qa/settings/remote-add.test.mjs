import assert from "node:assert/strict";
import { test } from "node:test";
import { completion, directoryCompletion } from "../../cmd/lunar/web/remote-add-model.js";

globalThis.addEventListener = () => {};
const { machineName } = await import("../../cmd/lunar/web/remote-dialog.js");

test("SSH targets show the entered destination until a resolved address is available", () => {
  const destination = "lab";
  const canonical = { user: "dev", host: "lab.example.invalid" };
  assert.equal(machineName(undefined, destination), "lab");
  assert.equal(machineName({ destination, canonical: { user: "dev" } }), "lab");
  assert.equal(machineName({ destination, canonical }), "dev@lab.example.invalid");
  assert.equal(machineName({ destination, canonical: { ...canonical, port: 22 } }), "dev@lab.example.invalid");
  assert.equal(machineName({ destination, canonical: { user: "dev", host: "2001:db8::1", port: 2222 } }),
    "dev@[2001:db8::1]:2222");
});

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
