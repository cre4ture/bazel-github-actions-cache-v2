"use strict";

const fs = require("node:fs");
const { spawnSync } = require("node:child_process");
const {
  formatBytes,
  formatCount,
  logExcerpt,
  request,
  safeTemporaryDirectory,
  setOutput,
} = require("./lib");

const sleep = (milliseconds) => new Promise((resolve) => setTimeout(resolve, milliseconds));

function processExists(pid) {
  try {
    process.kill(pid, 0);
    return true;
  } catch (error) {
    if (error.code === "ESRCH") return false;
    if (error.code === "EPERM") return true;
    throw error;
  }
}

async function waitForProcessExit(pid, timeoutMilliseconds) {
  const deadline = Date.now() + timeoutMilliseconds;
  while (processExists(pid)) {
    if (Date.now() >= deadline) return false;
    await sleep(100);
  }
  return true;
}

// buildSummary is separated from the post step so the rendered tables can
// be tested without standing a server up.
function buildSummary(stats) {
  const count = (name) => formatCount(stats[name] ?? 0);
  const bytes = (name) => formatBytes(stats[name] ?? 0);
  const declared = Number(stats.pack_bytes_declared ?? 0);
  const packed = ["packs_discovered", "pack_downloads", "pack_uploads"].some(
    (name) => Number(stats[name] ?? 0) > 0,
  );
  // Collapsing the detail hides an error count behind a click, so the total
  // is surfaced here: a non-zero value is the cue to expand.
  const failures = [
    "backend_load_errors",
    "backend_save_errors",
    "manifest_discovery_errors",
    "manifest_load_errors",
    "asset_fetch_errors",
  ].reduce((total, name) => total + Number(stats[name] ?? 0), 0);

  const headline = [
    ["Hits", count("hits")],
    ["Misses", count("misses")],
    ["Published uploads", count("uploads")],
    ...(packed
      ? [
          ["CARv2 pack downloads", count("pack_downloads")],
          ["Pack bytes transferred", bytes("pack_bytes_restored")],
          // Used over declared, since a transferred total is compressed and
          // so is not comparable with either.
          [
            "Pack yield",
            declared > 0
              ? `${((100 * Number(stats.pack_bytes_used ?? 0)) / declared).toFixed(1)}%`
              : "n/a",
          ],
        ]
      : []),
    ["Served", bytes("bytes_served")],
    ["Received", bytes("bytes_received")],
    ["Errors", formatCount(failures)],
  ];

  // Everything the JSON carries that is not in the headline, so expanding
  // always answers the question rather than sending you to the raw output.
  const detail = [
    ["Requests", count("requests")],
    ["Operations", count("operations")],
    ["Missing action results", count("misses_ac")],
    ["Missing CAS objects", count("misses_cas")],
    ["Failed presence checks", count("misses_presence")],
    ["Unusable action results", count("misses_rejected")],
    ["Misses from degraded backend", count("misses_degraded")],
    ["Rejected requests", count("rejected_requests")],
    ["Deduplicated uploads", count("deduplicated_uploads")],
    ["Read-only discarded uploads", count("discarded_uploads")],
    ["Upload throttle waits", count("throttle_waits")],
    ["CARv2 pack uploads", count("pack_uploads")],
    ["Manifest uploads", count("manifest_uploads")],
    ["Pack retention renewals", count("pack_renewals")],
    ["Unavailable packs skipped", count("pack_loads_skipped")],
    ["Compressed blocks", count("compressed_blocks")],
    ["Saved by compression", bytes("compression_saved_bytes")],
    ["Packs discovered", count("packs_discovered")],
    ["Manifests discovered", count("manifests_discovered")],
    ["Manifests skipped", count("manifests_skipped")],
    ["Orphaned manifests", count("manifests_orphaned")],
    ["Manifest discovery errors", count("manifest_discovery_errors")],
    ["Manifest load errors", count("manifest_load_errors")],
    ["Action keys with several results", count("action_digest_conflicts")],
    ["Validated action results", count("validated_action_results")],
    ["Incomplete action results", count("incomplete_action_results")],
    ["Invalid action results", count("invalid_action_results")],
    ["Skipped action-result uploads", count("skipped_action_result_uploads")],
    ["Asset requests", count("asset_requests")],
    ["Asset hits", count("asset_hits")],
    ["Asset downloads", count("asset_downloads")],
    ["Asset requests rejected", count("asset_rejected")],
    ["Asset fetch errors", count("asset_fetch_errors")],
    ["Backend requests", count("backend_requests")],
    ["Backend downloads", count("backend_downloads")],
    ["Backend existence checks", count("backend_existence_checks")],
    ["Backend load errors", count("backend_load_errors")],
    ["Backend save errors", count("backend_save_errors")],
    ["Pack content restored", bytes("pack_bytes_declared")],
    ["Pack content used", bytes("pack_bytes_used")],
    ...(packed ? [] : [["Pack bytes transferred", bytes("pack_bytes_restored")]]),
  ];

  const table = (rows) => [
    "| Metric | Value |",
    "|---|---:|",
    ...rows.map(([label, value]) => `| ${label} | ${value} |`),
  ];
  const summary = [
    "### Bazel GitHub Actions cache v2",
    "",
    ...table(headline),
    "",
    "<details>",
    "<summary>All statistics</summary>",
    // A table needs a blank line after the summary tag to render at all.
    "",
    ...table(detail),
    "",
    "</details>",
    "",
  ].join("\n");
  return summary;
}

const logEntryName = "cache-server.log";
const logUploadTimeoutSeconds = 120;

// publishLog keeps the whole server log as a job artifact, since the excerpt
// printed to the job output drops the middle of a long one. The server binary
// does the upload because a crashed server cannot publish its own log.
function publishLog({
  binary,
  logFile,
  name,
  spawn = spawnSync,
  write = (text) => process.stdout.write(text),
  warn = (text) => process.stderr.write(text),
}) {
  if (!name) {
    return false;
  }
  if (!binary || !fs.existsSync(binary)) {
    warn("::warning::cannot publish the cache server log: the server binary is gone\n");
    return false;
  }
  const result = spawn(
    binary,
    [
      "upload-artifact",
      "--name",
      name,
      "--file",
      logFile,
      "--entry-name",
      logEntryName,
      "--timeout",
      `${logUploadTimeoutSeconds}s`,
    ],
    { encoding: "utf8", timeout: (logUploadTimeoutSeconds + 30) * 1000, stdio: ["ignore", "pipe", "pipe"] },
  );
  if (result.error || result.status !== 0) {
    const reason = result.error?.message || String(result.stderr || "").trim() || `exit status ${result.status}`;
    warn(`::warning::cannot publish the cache server log: ${reason.replaceAll("\n", " ")}\n`);
    return false;
  }
  write(String(result.stdout || ""));
  return true;
}

function publishHiddenLockfile({
  binary,
  workspace,
  lockfile,
  primary,
  matched,
  publish = matched !== primary,
  publishIfChanged = true,
  timeoutSeconds,
  spawn = spawnSync,
  write = (text) => process.stdout.write(text),
  warn = (text) => process.stderr.write(text),
}) {
  if (!binary || !lockfile || !primary) {
    return null;
  }
  const result = spawn(
    binary,
    [
      "hidden-lockfile",
      "save",
      "--workspace",
      workspace,
      "--lockfile",
      lockfile,
      "--key",
      primary,
      "--timeout",
      `${timeoutSeconds}s`,
      `--publish=${publish}`,
      `--publish-if-changed=${publishIfChanged}`,
    ],
    { encoding: "utf8", timeout: (timeoutSeconds + 30) * 1000, stdio: ["ignore", "pipe", "pipe"] },
  );
  if (result.error || result.status !== 0) {
    const reason = result.error?.message || String(result.stderr || "").trim() || `exit status ${result.status}`;
    warn(`::warning::cannot save the hidden Bazel lockfile: ${reason.replaceAll("\n", " ")}\n`);
    return null;
  }
  if (result.stderr) {
    write(String(result.stderr));
  }
  let saved;
  try {
    saved = JSON.parse(result.stdout);
  } catch (error) {
    warn(`::warning::cannot parse hidden Bazel lockfile save result: ${error.message}\n`);
    return null;
  }
  if (
    typeof saved.changed !== "boolean" ||
    typeof saved.previously_existed !== "boolean" ||
    typeof saved.saved !== "boolean" ||
    typeof saved.key !== "string"
  ) {
    warn("::warning::hidden Bazel lockfile save returned invalid metadata\n");
    return null;
  }
  const message = saved.changed
    ? saved.previously_existed
      ? `The hidden Bazel lockfile changed during the post refresh${saved.saved ? " and was saved" : "; publication was skipped"}.\n`
      : `The hidden Bazel lockfile was created during the post refresh${saved.saved ? " and was saved" : "; publication was skipped"}.\n`
    : `The hidden Bazel lockfile was unchanged during the post refresh${saved.saved ? ` and was saved as ${saved.key}` : "; exact-hit publication was skipped"}.\n`;
  write(message);
  return saved;
}

function buildHiddenLockfileSummary(status) {
  if (!status?.enabled) return "";
  let result;
  let detail;
  if (status.saved) {
    if (!status.saved.changed) {
      result = "Unchanged";
      detail = "The configured primary-key inputs reproduced the restored lockfile.";
    } else if (!status.saved.previously_existed) {
      result = "Created during refresh";
      detail = "No hidden lockfile was restored, so this does not establish whether the key-file list is complete.";
    } else {
      result = "Changed during refresh";
      detail = "The refreshed output differed from the restored lockfile. Check that `hidden-lockfile-key-files` includes every significant undeclared input.";
      if (status.strict) {
        result += " (failed)";
        detail += " The action is configured to fail on this condition, and the changed lockfile was not published.";
      }
    }
  } else {
    result = status.reason;
    detail = status.detail;
  }
  return [
    "### Hidden Bazel lockfile",
    "",
    "| Result | Details |",
    "|---|---|",
    `| ${result} | ${detail} |`,
    "",
  ].join("\n");
}

function hiddenLockfileChangeViolation({ failOnChange, matched, saved }) {
  return Boolean(
    failOnChange &&
    matched &&
    saved?.changed &&
    saved.previously_existed,
  );
}

function reportLog({ logFile, name, binary, print }) {
  if (!logFile || !fs.existsSync(logFile)) {
    return;
  }
  if (print) {
    const log = fs.readFileSync(logFile, "utf8");
    const where = name ? `; the full log is published as artifact "${name}"` : "";
    process.stdout.write(`Cache server log (${formatBytes(Buffer.byteLength(log))}${where}):\n${logExcerpt(log)}`);
    if (log && !log.endsWith("\n")) {
      process.stdout.write("\n");
    }
  }
  publishLog({ binary, logFile, name });
}

async function post() {
  const url = process.env.STATE_url;
  const token = process.env.STATE_shutdown_token;
  const pid = Number.parseInt(process.env.STATE_pid || "", 10);
  const statsFile = process.env.STATE_stats_file;
  const logFile = process.env.STATE_log_file;
  const logArtifact = process.env.STATE_log_artifact || "";
  const binary = process.env.STATE_binary;
  const tempDir = process.env.STATE_temp_dir;
  const shutdownWaitSeconds = Number.parseInt(process.env.STATE_shutdown_wait_seconds || "330", 10);
  const hiddenLockfileEnabled = Boolean(process.env.STATE_hidden_lockfile);
  const hiddenLockfileWrite = process.env.STATE_hidden_lockfile_write === "true";
  const hiddenLockfilePrimary = process.env.STATE_hidden_lockfile_primary;
  const hiddenLockfileMatched = process.env.STATE_hidden_lockfile_matched || "";
  const hiddenLockfileFailOnChange =
    process.env.STATE_hidden_lockfile_fail_on_change === "true";
  let hiddenLockfileViolation = false;
  let hiddenLockfileStatus = {
    enabled: hiddenLockfileEnabled,
    reason: "Not refreshed",
    detail: "Hidden-lockfile persistence is read-only for this job.",
  };
  setOutput("hidden-lockfile-changed", "unknown");
  if (hiddenLockfileWrite) {
    const saved = publishHiddenLockfile({
      binary,
      workspace: process.env.GITHUB_WORKSPACE || process.cwd(),
      lockfile: process.env.STATE_hidden_lockfile,
      primary: hiddenLockfilePrimary,
      matched: hiddenLockfileMatched,
      publish: hiddenLockfileMatched !== hiddenLockfilePrimary,
      publishIfChanged: !(hiddenLockfileFailOnChange && hiddenLockfileMatched),
      timeoutSeconds: Math.max(1, Number.parseInt(process.env.STATE_hidden_lockfile_timeout || "", 10) || 300),
    });
    if (saved) {
      hiddenLockfileStatus = { enabled: hiddenLockfileEnabled, saved };
      setOutput("hidden-lockfile-changed", String(saved.changed));
      hiddenLockfileViolation = hiddenLockfileChangeViolation({
        failOnChange: hiddenLockfileFailOnChange,
        matched: hiddenLockfileMatched,
        saved,
      });
      if (hiddenLockfileViolation) {
        hiddenLockfileStatus.strict = true;
      }
    } else {
      hiddenLockfileStatus = {
        enabled: hiddenLockfileEnabled,
        reason: "Refresh or save failed",
        detail: "See the post-step warning; the job is not failed.",
      };
    }
  }
  const hasProcess = Number.isSafeInteger(pid) && pid > 0;
  const canShutdown = Boolean(hasProcess && url && token);
  if (!hasProcess) {
    // The main step already printed an excerpt when the server failed to start.
    reportLog({ logFile, name: logArtifact, binary, print: false });
    process.stdout.write("Cache server process state is absent; no shutdown is needed.\n");
  }

  if (canShutdown) {
    try {
      const response = await request(`${url}/shutdown`, {
        method: "POST",
        headers: { "X-Shutdown-Token": token },
        timeout: 3000,
      });
      if (response.status !== 202) {
        process.stderr.write(`::warning::cache shutdown returned HTTP ${response.status}\n`);
      }
    } catch (error) {
      process.stderr.write(`::warning::cache shutdown request failed: ${error.message}\n`);
    }
  }

  const shutdownMilliseconds = Number.isSafeInteger(shutdownWaitSeconds) && shutdownWaitSeconds > 0
    ? shutdownWaitSeconds * 1000
    : 330_000;
  let stopped = !hasProcess || await waitForProcessExit(pid, canShutdown ? shutdownMilliseconds : 0);
  if (!stopped) {
    // Node terminates the process unconditionally on Windows; it does not
    // deliver a graceful SIGTERM. Wait for released file handles on every OS.
    process.stderr.write("::warning::cache server did not stop gracefully; terminating it\n");
    try {
      process.kill(pid, "SIGTERM");
    } catch (error) {
      if (error.code !== "ESRCH") {
        process.stderr.write(`::warning::cannot terminate cache server: ${error.message}\n`);
      }
    }
    stopped = await waitForProcessExit(pid, 10_000);
    if (!stopped) {
      process.stderr.write("::warning::cache server ignored termination; killing it\n");
      try {
        process.kill(pid, "SIGKILL");
      } catch (error) {
        if (error.code !== "ESRCH") {
          process.stderr.write(`::warning::cannot kill cache server: ${error.message}\n`);
        }
      }
      stopped = await waitForProcessExit(pid, 10_000);
    }
  }

  let stats = {};
  if (statsFile && fs.existsSync(statsFile)) {
    try {
      stats = JSON.parse(fs.readFileSync(statsFile, "utf8"));
      setOutput("final-stats", JSON.stringify(stats));
    } catch (error) {
      process.stderr.write(`::warning::cannot read final cache statistics: ${error.message}\n`);
    }
  }
  if (process.env.GITHUB_STEP_SUMMARY) {
    fs.appendFileSync(
      process.env.GITHUB_STEP_SUMMARY,
      buildSummary(stats) + buildHiddenLockfileSummary(hiddenLockfileStatus),
    );
  }

  if (hasProcess) {
    reportLog({ logFile, name: logArtifact, binary, print: true });
  }
  if (!stopped) {
    process.stderr.write("::warning::cache server is still running; leaving its temporary directory intact\n");
  }
  if (tempDir && stopped) {
    try {
      fs.rmSync(safeTemporaryDirectory(tempDir), { recursive: true, force: true });
    } catch (error) {
      process.stderr.write(`::warning::cannot remove cache temporary directory: ${error.message}\n`);
    }
  }
  if (hiddenLockfileViolation) {
    process.stderr.write(
      "::error::hidden Bazel lockfile changed after restore; the configured cache key is incomplete\n",
    );
    process.exitCode = 1;
  }
}

if (require.main === module) {
  post().catch((error) => {
    process.stderr.write(`::warning::cache post-step failed: ${error.message}\n`);
  });
}

module.exports = {
  buildHiddenLockfileSummary,
  buildSummary,
  hiddenLockfileChangeViolation,
  processExists,
  publishHiddenLockfile,
  publishLog,
  waitForProcessExit,
};
