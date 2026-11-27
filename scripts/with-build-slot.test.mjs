import test from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { shouldUseBuildSlot, wrapWithBuildSlot } from "./with-build-slot.mjs";

test("agentsview with-build-slot gates on win32, non-CI, and existing build-slot.js", (t) => {
  const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "agentsview-bs-"));
  t.after(() => fs.rmSync(tmp, { recursive: true, force: true }));
  const fake = path.join(tmp, "build-slot.js");
  fs.writeFileSync(fake, "");

  assert.equal(shouldUseBuildSlot({ BUILD_SLOT_PATH: fake }, "win32"), true);
  assert.equal(shouldUseBuildSlot({ BUILD_SLOT_PATH: fake, CI: "1" }, "win32"), false);
  assert.equal(shouldUseBuildSlot({ BUILD_SLOT_PATH: fake }, "linux"), false);
  assert.equal(shouldUseBuildSlot({ BUILD_SLOT_PATH: path.join(tmp, "missing.js") }, "win32"), false);

  const wrapped = wrapWithBuildSlot("compile", "go", ["build", "./cmd/agentsview"], { BUILD_SLOT_PATH: fake }, "win32");
  assert.equal(wrapped.delegated, true);
  assert.deepEqual(wrapped.args, [fake, "--queue", "compile", "--", "go", "build", "./cmd/agentsview"]);

  const direct = wrapWithBuildSlot("compile", "go", ["build", "./cmd/agentsview"], { BUILD_SLOT_PATH: fake, CI: "true" }, "win32");
  assert.equal(direct.delegated, false);
  assert.equal(direct.command, "go");
});
