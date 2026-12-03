"use strict";

const test = require("node:test");
const assert = require("node:assert/strict");

const {
  artifactName,
  keyFileList,
  restoreHiddenLockfile,
  serverArchitecture,
  startupTimeoutMilliseconds,
} = require("./main");

test("the server supports Linux and Windows amd64/arm64 and Apple Silicon macOS", () => {
  assert.equal(serverArchitecture("linux", "x64"), "amd64");
  assert.equal(serverArchitecture("linux", "arm64"), "arm64");
  assert.equal(serverArchitecture("darwin", "arm64"), "arm64");
  assert.equal(serverArchitecture("win32", "x64"), "amd64");
  assert.equal(serverArchitecture("win32", "arm64"), "arm64");
});

test("Intel macOS and unsupported runner platforms or architectures are rejected", () => {
  assert.throws(() => serverArchitecture("darwin", "x64"), /macOS requires Apple Silicon/);
  assert.throws(() => serverArchitecture("darwin", "ia32"), /macOS requires Apple Silicon/);
  assert.throws(() => serverArchitecture("linux", "riscv64"), /unsupported Linux architecture/);
  assert.throws(() => serverArchitecture("win32", "ia32"), /unsupported Windows architecture/);
  for (const platform of ["freebsd", undefined]) {
    assert.throws(() => serverArchitecture(platform, "arm64"), /supports Linux, Apple Silicon macOS, and Windows/);
  }
});

test("startup waits for the configured manifest-discovery deadline", () => {
  assert.equal(startupTimeoutMilliseconds(300), 300_000);
});

function withInput(name, value, run) {
  const key = `INPUT_${name.toUpperCase()}`;
  const previous = process.env[key];
  process.env[key] = value;
  try {
    return run();
  } finally {
    if (previous === undefined) delete process.env[key];
    else process.env[key] = previous;
  }
}

test("artifact names are trimmed and may be empty to disable publishing", () => {
  assert.equal(withInput("log-artifact", "  bazel-cache-server-log ", () => artifactName("log-artifact")), "bazel-cache-server-log");
  assert.equal(withInput("log-artifact", "", () => artifactName("log-artifact")), "");
});

test("artifact names outside the safe character set are rejected", () => {
  assert.throws(
    () => withInput("log-artifact", "../server log", () => artifactName("log-artifact")),
    /log-artifact must match/,
  );
});

test("hidden-lockfile key files are parsed as non-empty workspace-relative lines", () => {
  assert.deepEqual(
    keyFileList(" pnpm-lock.yaml\r\n\r\nfrontend/package-lock.json \n"),
    ["pnpm-lock.yaml", "frontend/package-lock.json"],
  );
});

test("the hidden lockfile restore uses the cache-server subcommand and returns metadata", () => {
  let invocation;
  const restored = restoreHiddenLockfile({
    binary: "/tmp/cache-server",
    workspace: "/repo",
    keyFiles: ["pnpm-lock.yaml", "frontend/package-lock.json"],
    timeoutSeconds: 45,
    spawn: (command, args, options) => {
      invocation = { command, args, options };
      return {
        status: 0,
        stdout: JSON.stringify({
          lockfile: "/output/MODULE.bazel.lock",
          primary_key: "primary",
          matched_key: "fallback",
          cache_hit: false,
          warnings: ["listing was unavailable"],
        }),
        stderr: "",
      };
    },
    warn: () => {},
  });
  assert.equal(restored.matched_key, "fallback");
  assert.equal(invocation.command, "/tmp/cache-server");
  assert.deepEqual(invocation.args.slice(0, 8), [
    "hidden-lockfile",
    "restore",
    "--workspace",
    "/repo",
    "--timeout",
    "45s",
    "--key-file",
    "pnpm-lock.yaml",
  ]);
  assert.deepEqual(invocation.args.slice(-2), ["--key-file", "frontend/package-lock.json"]);
  assert.ok(invocation.options.timeout > 45_000);
});

test("a hidden lockfile restore command failure is surfaced", () => {
  assert.throws(
    () => restoreHiddenLockfile({
      binary: "/tmp/cache-server",
      workspace: "/repo",
      keyFiles: [],
      timeoutSeconds: 45,
      spawn: () => ({ status: 1, stdout: "", stderr: "MODULE.bazel is missing" }),
    }),
    /MODULE\.bazel is missing/,
  );
});
