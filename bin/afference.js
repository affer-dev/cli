#!/usr/bin/env node
import { spawn } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

const __filename = fileURLToPath(import.meta.url);
const __dirname = path.dirname(__filename);

const target = `${process.platform}-${process.arch}`;
const binaryName = process.platform === "win32" ? "afference.exe" : "afference";
const binPath = path.resolve(__dirname, "..", "dist", target, binaryName);

if (!fs.existsSync(binPath)) {
  console.error(
    `afference does not bundle a prebuilt binary for ${process.platform}/${process.arch} (${binPath} not found).`
  );
  process.exit(1);
}

if (process.platform !== "win32") {
  try {
    fs.chmodSync(binPath, 0o755);
  } catch {
    // Best-effort when filesystem or global prefix is read-only.
  }
}

const child = spawn(binPath, process.argv.slice(2), {
  stdio: "inherit",
});

const signals = ["SIGINT", "SIGTERM", "SIGHUP"];
const handlers = new Map();
for (const sig of signals) {
  const fn = () => {
    if (!child.killed) {
      try {
        child.kill(sig);
      } catch {
        // Ignore if child already exited.
      }
    }
  };
  handlers.set(sig, fn);
  process.on(sig, fn);
}

const cleanup = () => {
  for (const [sig, fn] of handlers) {
    process.off(sig, fn);
  }
};

child.on("error", (err) => {
  cleanup();
  console.error(`failed to start afference: ${err.message}`);
  process.exit(1);
});

child.on("exit", (code, signal) => {
  cleanup();
  if (signal) {
    const num = { SIGHUP: 1, SIGINT: 2, SIGTERM: 15 }[signal] ?? 1;
    process.exit(128 + num);
  }
  process.exit(code ?? 0);
});
