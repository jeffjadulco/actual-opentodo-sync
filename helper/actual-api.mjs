#!/usr/bin/env node
/**
 * actual-api.mjs - JSON-lines bridge between the Go CLI and Actual Budget.
 *
 * Actual deliberately has no HTTP API for budget data; the only supported way
 * in is the official @actual-app/api Node package. This helper keeps that
 * dependency in one small file and speaks one JSON request/response per line
 * on stdin/stdout, so a single Node process can serve many calls in one sync
 * run without re-downloading the budget each time.
 *
 * Requests:  {"id":1,"cmd":"ping"}
 *            {"id":2,"cmd":"snapshot","from":"2026-01-01","to":"2026-12-31"}
 *            {"id":3,"cmd":"post","items":[{"id":"...","date":"2026-12-01"}]}
 *            {"id":4,"cmd":"shutdown"}
 * Responses: {"id":1,"ok":true,"data":{...}}
 *            {"id":1,"ok":false,"error":{"message":"...","code":"..."}}
 *
 * Everything written by Actual, Node or this file that is not a response goes
 * to stderr; stdout carries protocol data only.
 */

import { createInterface } from "node:readline";
import { mkdirSync, readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { tmpdir } from "node:os";

// Keep stdout clean: anything using console.log/info/debug goes to stderr.
for (const method of ["log", "info", "debug", "warn"]) {
  console[method] = (...args) => console.error(...args);
}

const env = process.env;
const serverURL = (env.ACTUAL_SERVER_URL || "").trim();
const syncID = (env.ACTUAL_SYNC_ID || "").trim();
const apiKey = (env.ACTUAL_API_KEY || "").trim();
const password = (env.ACTUAL_PASSWORD || "").trim();
const budgetPassword = (env.ACTUAL_BUDGET_PASSWORD || "").trim();
const dataDir =
  (env.ACTUAL_DATA_DIR || "").trim() ||
  join(tmpdir(), "actual-opentodo-sync", "actual");

let api = null;
let internal = null;
let initPromise = null;
let initDone = false;
let shuttingDown = false;

function fail(message, code) {
  const err = new Error(message);
  if (code) err.code = code;
  return err;
}

async function loadModule() {
  if (api) return;
  try {
    api = await import("@actual-app/api");
  } catch (error) {
    throw fail(
      `Cannot load @actual-app/api (${error.message}). ` +
        "Install the helper dependencies once: npm install --prefix <repo>/helper",
      "helper_dependency_missing",
    );
  }
}

async function initOnce() {
  if (initDone) return;
  if (initPromise) return initPromise;

  initPromise = (async () => {
    await loadModule();

    if (!serverURL) throw fail("ACTUAL_SERVER_URL is not set", "config");
    if (!syncID) throw fail("ACTUAL_SYNC_ID is not set", "config");
    if (!apiKey && !password) {
      throw fail("Set ACTUAL_API_KEY or ACTUAL_PASSWORD", "config");
    }

    if (dataDir) {
      // The API expects its cache directory to exist.
      try {
        mkdirSync(dataDir, { recursive: true });
      } catch (error) {
        throw fail(
          `Cannot create the Actual cache directory "${dataDir}": ${error.message}. ` +
            'Set ACTUAL_DATA_DIR to a writable directory (for Docker, mount a volume there).',
          'cache_dir',
        );
      }
    }

    const initConfig = { dataDir: dataDir || undefined, serverURL };
    if (apiKey) {
      initConfig.sessionToken = apiKey;
    } else {
      initConfig.password = password;
    }

    internal = await api.init(initConfig);
    if (!internal && api.internal) internal = api.internal;

    const downloadOptions = {};
    if (budgetPassword) downloadOptions.password = budgetPassword;
    await api.downloadBudget(syncID, downloadOptions);

    initDone = true;
  })();

  try {
    await initPromise;
  } catch (error) {
    initPromise = null;
    throw error;
  }
}

function roundToCents(value) {
  return typeof value === "number" && Number.isFinite(value)
    ? Math.round(value)
    : value;
}

// refresh pulls changes other clients made since the last call. The CLI starts
// a fresh helper per run, but a long-lived helper (or a slow run) must not act
// on a stale local copy.
async function refresh() {
  await api.sync();
}

async function snapshot(from, to) {
  await initOnce();

  try {
    await refresh();
  } catch (error) {
    console.error(
      `warning: could not sync with Actual before reading: ${error.message}`,
    );
  }

  const [schedules, accounts, payees] = await Promise.all([
    api.getSchedules(),
    api.getAccounts(),
    api.getPayees(),
  ]);

  const accountNames = new Map(accounts.map((a) => [a.id, a.name]));
  const payeeNames = new Map(payees.map((p) => [p.id, p.name]));

  const accountIDs = new Set();
  for (const schedule of schedules) {
    if (schedule.account) accountIDs.add(schedule.account);
  }

  const transactions = [];
  for (const accountID of accountIDs) {
    try {
      const rows = await api.getTransactions(accountID, from, to);
      for (const tx of rows) {
        if (!tx || !tx.schedule || tx.tombstone) continue;
        transactions.push({
          id: tx.id,
          account: tx.account,
          schedule: tx.schedule,
          date: tx.date,
          amount: roundToCents(tx.amount),
          payee: tx.payee || null,
        });
      }
    } catch (error) {
      // A closed or removed account must not hide the other schedules.
      console.error(
        `warning: cannot read transactions for account ${accountID}: ${error.message}`,
      );
    }
  }

  return {
    server_time: new Date().toISOString(),
    schedules: schedules.map((schedule) => ({
      id: schedule.id,
      name: schedule.name || "",
      rule: schedule.rule || "",
      next_date: schedule.next_date || "",
      completed: Boolean(schedule.completed),
      posts_transaction: Boolean(schedule.posts_transaction),
      payee: schedule.payee || null,
      account: schedule.account || null,
      amount: schedule.amount ?? null,
      amountOp: schedule.amountOp || "is",
      date: schedule.date ?? null,
      payee_name: schedule.payee ? payeeNames.get(schedule.payee) || "" : "",
      account_name: schedule.account
        ? accountNames.get(schedule.account) || ""
        : "",
    })),
    transactions,
  };
}

async function post(items) {
  await initOnce();

  if (!internal || typeof internal.send !== "function") {
    throw fail(
      "This @actual-app/api version does not expose the internal handler needed " +
        "to post a scheduled transaction. Update @actual-app/api.",
      "helper_api_too_old",
    );
  }

  // Refresh first: if another client already posted or advanced this schedule,
  // posting the same occurrence again would duplicate the transaction.
  await refresh();
  const current = new Map((await api.getSchedules()).map((s) => [s.id, s]));

  const posted = [];
  const postedItems = [];
  const errors = [];

  for (const item of items) {
    if (!item || !item.id) {
      errors.push({ id: "", message: "missing schedule id" });
      continue;
    }
    const schedule = current.get(item.id);
    if (!schedule) {
      errors.push({
        id: item.id,
        message: "schedule no longer exists in Actual",
      });
      continue;
    }
    if (schedule.completed) {
      errors.push({
        id: item.id,
        message: "schedule is already completed in Actual",
      });
      continue;
    }
    if (item.date && schedule.next_date && schedule.next_date !== item.date) {
      errors.push({
        id: item.id,
        message: `not posting: the schedule already moved to ${schedule.next_date}`,
      });
      continue;
    }
    try {
      // This is the same handler the Actual UI's "Post transaction" action
      // calls: it creates the transaction linked to the schedule and, for a
      // future occurrence, advances the schedule immediately.
      await internal.send("schedule/post-transaction", {
        id: item.id,
        today: false,
      });
      posted.push(item.id);
      postedItems.push({ id: item.id, date: item.date });
    } catch (error) {
      errors.push({ id: item.id, message: error?.message || String(error) });
    }
  }

  if (posted.length > 0) {
    try {
      await internal.send("sync");
    } catch (error) {
      errors.push({
        id: "",
        message: `posted locally but sync failed: ${error?.message || error}`,
      });
    }

    // A schedule due today or earlier is not advanced by the post itself;
    // Actual's schedule service does that after a sync. If it has not run, move
    // only the schedules this call posted, so nothing else is auto-posted.
    let current = [];
    try {
      current = await api.getSchedules();
    } catch (error) {
      errors.push({
        id: "",
        message: `cannot re-read schedules: ${error?.message || error}`,
      });
    }
    const byId = new Map(current.map((s) => [s.id, s]));
    let skipped = false;
    for (const item of postedItems) {
      const schedule = byId.get(item.id);
      if (!schedule || schedule.completed) continue;
      if (schedule.next_date !== item.date) continue;
      try {
        await internal.send("schedule/skip-next-date", { id: item.id });
        skipped = true;
      } catch (error) {
        errors.push({
          id: item.id,
          message: `posted, but the schedule did not advance: ${error?.message || error}`,
        });
      }
    }
    if (skipped) {
      try {
        await internal.send("sync");
      } catch (error) {
        errors.push({
          id: "",
          message: `sync after advancing schedules failed: ${error?.message || error}`,
        });
      }
    }
  }

  let schedules = [];
  try {
    schedules = await api.getSchedules();
  } catch (error) {
    errors.push({
      id: "",
      message: `cannot re-read schedules: ${error?.message || error}`,
    });
  }

  return {
    posted,
    errors,
    schedules: schedules.map((schedule) => ({
      id: schedule.id,
      name: schedule.name || "",
      next_date: schedule.next_date || "",
      completed: Boolean(schedule.completed),
      date: schedule.date ?? null,
    })),
  };
}

async function ping() {
  await initOnce();
  let apiVersion = "unknown";
  try {
    const { createRequire } = await import("node:module");
    const require = createRequire(import.meta.url);
    let pkgPath = "";
    try {
      pkgPath = require.resolve("@actual-app/api/package.json");
    } catch {
      pkgPath = join(
        dirname(require.resolve("@actual-app/api")),
        "..",
        "package.json",
      );
    }
    apiVersion = JSON.parse(readFileSync(pkgPath, "utf8")).version;
  } catch {
    // Version is informational only.
  }
  let budgetName = "";
  try {
    const budgets = await api.getBudgets();
    const match = budgets.find(
      (b) =>
        b.id === syncID || b.groupId === syncID || b.cloudFileId === syncID,
    );
    budgetName = match?.name || "";
  } catch {
    // Budget list is informational only.
  }
  return {
    server_version: "",
    budget_name: budgetName,
    api_version: apiVersion,
  };
}

async function shutdown() {
  if (shuttingDown) return;
  shuttingDown = true;
  try {
    if (initDone) await api.shutdown();
  } catch (error) {
    console.error(`warning: shutdown failed: ${error?.message || error}`);
  }
}

async function dispatch(request) {
  switch (request.cmd) {
    case "ping":
      return ping();
    case "snapshot":
      return snapshot(request.from, request.to);
    case "post":
      return post(Array.isArray(request.items) ? request.items : []);
    case "shutdown":
      await shutdown();
      return { ok: true };
    default:
      throw fail(
        `unknown command ${JSON.stringify(request.cmd)}`,
        "unknown_command",
      );
  }
}

function writeLine(obj) {
  process.stdout.write(`${JSON.stringify(obj)}\n`);
}

const rl = createInterface({ input: process.stdin, crlfDelay: Infinity });

// Requests are handled strictly in order. The Go client waits for each answer
// before sending the next one, but a piped batch (or a shutdown racing a
// snapshot) must not lose responses or exit early.
let queue = Promise.resolve();

rl.on("line", (line) => {
  const text = line.trim();
  if (!text) return;

  let request;
  try {
    request = JSON.parse(text);
  } catch (error) {
    writeLine({
      id: null,
      ok: false,
      error: { message: `invalid JSON request: ${error.message}` },
    });
    return;
  }

  const id = request.id ?? null;
  queue = queue
    .then(() => dispatch(request))
    .then((data) => {
      writeLine({ id, ok: true, data });
      if (request.cmd === "shutdown") {
        rl.close();
        process.exit(0);
      }
    })
    .catch((error) => {
      writeLine({
        id,
        ok: false,
        error: {
          message: error?.message || String(error),
          code: error?.code || "",
        },
      });
    });
});

for (const signal of ["SIGINT", "SIGTERM"]) {
  process.on(signal, async () => {
    await shutdown();
    process.exit(0);
  });
}

process.on("uncaughtException", (error) => {
  console.error(`fatal: ${error?.stack || error}`);
  process.exit(1);
});

process.on("unhandledRejection", (error) => {
  console.error(`fatal: ${error?.stack || error}`);
  process.exit(1);
});
