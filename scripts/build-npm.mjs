import { execFileSync } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const rootDir = path.resolve(__dirname, "..");
const outRoot = path.join(rootDir, "dist");

const targets = [
  { platform: "win32", arch: "x64", goos: "windows", goarch: "amd64", bin: "afference.exe" },
  { platform: "win32", arch: "arm64", goos: "windows", goarch: "arm64", bin: "afference.exe" },
  { platform: "linux", arch: "x64", goos: "linux", goarch: "amd64", bin: "afference" },
  { platform: "linux", arch: "arm64", goos: "linux", goarch: "arm64", bin: "afference" },
  { platform: "darwin", arch: "x64", goos: "darwin", goarch: "amd64", bin: "afference" },
  { platform: "darwin", arch: "arm64", goos: "darwin", goarch: "arm64", bin: "afference" },
];

fs.rmSync(path.join(rootDir, "vendor"), { recursive: true, force: true });
fs.rmSync(outRoot, { recursive: true, force: true });

for (const t of targets) {
  const outDir = path.join(outRoot, `${t.platform}-${t.arch}`);
  fs.mkdirSync(outDir, { recursive: true });
  const outPath = path.join(outDir, t.bin);
  console.log(`Building ${t.platform}-${t.arch} -> ${path.relative(rootDir, outPath)}`);
  execFileSync("go", ["build", "-trimpath", "-ldflags=-s -w", "-o", outPath, "./cmd/afference"], {
    cwd: rootDir,
    stdio: "inherit",
    env: {
      ...process.env,
      CGO_ENABLED: "0",
      GOOS: t.goos,
      GOARCH: t.goarch,
    },
  });
  if (t.platform !== "win32") {
    fs.chmodSync(outPath, 0o755);
  }
}

console.log("npm dist binaries ready.");
