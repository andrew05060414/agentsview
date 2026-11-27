import { existsSync } from "node:fs";
import { spawnSync } from "node:child_process";
import path from "node:path";
import { fileURLToPath } from "node:url";

export const DEFAULT_BUILD_SLOT_PATH = "D:\\Andrew\\Code\\tools\\build-slot.js";

export function resolveBuildSlotPath(env = process.env) {
  return env.BUILD_SLOT_PATH !== undefined ? env.BUILD_SLOT_PATH : DEFAULT_BUILD_SLOT_PATH;
}

export function shouldUseBuildSlot(env = process.env, platform = process.platform) {
  if (platform !== "win32" || env.CI) return false;
  const p = resolveBuildSlotPath(env);
  return Boolean(p) && existsSync(p);
}

export function wrapWithBuildSlot(queue, command, args, env = process.env, platform = process.platform) {
  if (shouldUseBuildSlot(env, platform)) {
    return {
      command: process.execPath,
      args: [resolveBuildSlotPath(env), "--queue", queue || "compile", "--", command, ...args],
      delegated: true,
    };
  }
  return { command, args, delegated: false };
}

export function runWithBuildSlot(queue, command, args, options = {}) {
  const env = options.env ?? process.env;
  const inv = wrapWithBuildSlot(queue, command, args, env, process.platform);
  return spawnSync(inv.command, inv.args, {
    cwd: options.cwd,
    env,
    stdio: options.stdio ?? "inherit",
    shell: false,
    windowsHide: true,
  });
}

if (process.argv[1] && path.resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  const raw = process.argv.slice(2);
  const sep = raw.indexOf("--");
  const opts = sep >= 0 ? raw.slice(0, sep) : [];
  const cmd = sep >= 0 ? raw.slice(sep + 1) : raw;
  let queue = "compile";
  for (let i = 0; i < opts.length; i += 1) {
    if (opts[i] === "--queue") queue = opts[++i] ?? "compile";
  }
  if (cmd.length === 0) {
    process.stderr.write("Usage: node scripts/with-build-slot.mjs [--queue <name>] -- <command> [args]\n");
    process.exit(2);
  }
  const res = runWithBuildSlot(queue, cmd[0], cmd.slice(1));
  if (res.error) {
    process.stderr.write(`[with-build-slot] ${res.error.message}\n`);
    process.exit(127);
  }
  process.exit(res.status === null ? 1 : res.status);
}
