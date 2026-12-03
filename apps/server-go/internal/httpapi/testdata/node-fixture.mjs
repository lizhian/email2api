import assert from "node:assert/strict";
import { copyFileSync } from "node:fs";
import { setTimeout as delay } from "node:timers/promises";
import Database from "better-sqlite3";
import { AppDatabase } from "../../../../server/src/database.ts";
import { buildApp } from "../../../../server/src/app.ts";

const [mode, path] = process.argv.slice(2);
const token = "synthetic-email2api-token-for-tests";
const mailboxPath = "Archive/\u8d26\u5355";
const headers = { authorization: `Bearer ${token}` };

async function seed(db, app) {
  const account = db.createAccount({ email: "fixture@gmail.com", password: "fixture-password" });
  const other = db.createAccount({ email: "other@qq.com", password: "other-password" });
  db.updateSettings({ defaultSenderName: "Fixture", pageSize: 20, remoteImageAllowlist: ["fixture@gmail.com"] });
  db.setFolderState(account.id, "custom", mailboxPath, "9");
  const content = {
    subject: "Verification & receipt",
    from: [{ address: "sender@example.com" }, { address: "service@example.com", name: "Service" }],
    to: [{ address: "fixture@gmail.com" }], cc: [], preview: "Use 123456", text: "Use 123456",
    html: "<p>Use <strong>123456</strong></p>",
    attachments: [{ id: "receipt", part: "2.1", filename: "\u8d26\u5355.pdf", contentType: "application/pdf", size: 42, encoding: "base64" }],
    labels: ["verification_code", "forwarded", "unsubscribe"], verificationCode: "123456",
    unsubscribeUrl: "https://example.com/unsubscribe", forwardedVia: "alias@example.com"
  };
  const legacyContent = {
    subject: "Older message", from: [], to: [], cc: [], preview: "", text: "", html: null,
    attachments: ["old.txt", { filename: "fallback.eml" }, { id: "part", part: "3", filename: "unknown.bin", contentType: "application/octet-stream", size: null }]
  };
  for (const [uid, id, owner, folder, time, read, body] of [
    [1, "node-z", account, "inbox", "2026-12-03T10:00:00.500Z", false, content],
    [2, "node-a", account, "inbox", "2026-12-03T10:00:00.500Z", true, content],
    [3, "node-junk", account, "junk", "2026-12-03T10:00:00.000Z", false, { ...content, attachments: [], labels: ["verification_code"] }],
    [4, "node-old", other, "inbox", "2026-12-03T09:59:59.999Z", false, legacyContent]
  ]) {
    db.upsertMessage({ id, accountId: owner.id, folder, mailboxPath: folder === "junk" ? "Junk" : mailboxPath,
      uid, uidValidity: "9", read, displayTime: time, content: body });
  }
  const list = "/api/v1/messages";
  const first = db.listMessages({ view: "all", limit: 1 });
  assert.equal(first.items[0].id, "node-z");
  assert.ok(first.nextCursor);
  const paths = [
    list, `${list}?limit=1`, `${list}?limit=1&cursor=${first.nextCursor}`,
    `${list}?view=unread`, `${list}?view=junk`,
    `${list}?accountId=${account.id}`, `${list}?accountId=00000000-0000-0000-0000-000000000000`,
    `${list}?filter=verification_code&filter=attachment&filter=forwarded&limit=1`,
    `${list}?filter=verification_code&filter=attachment&filter=forwarded&limit=1&cursor=${first.nextCursor}`,
    `${list}?filter=attachment&filter=attachment`,
    `${list}?after=2026-12-03T10:00:00.000Z&before=2026-12-03T10:00:00.500Z`,
    `${list}?after=2026-12-03T10:00:00.000%2B01:00`
  ];
  const checks = paths.map((path) => [path, 200]);
  checks.push(
    [`${list}/node-z`, 200],
    [`${list}/node-old`, 200],
    [`${list}/missing`, 404],
    [`${list}?accountId=wrong&view=bad&filter=wrong&filter=attachment&filter=forwarded&filter=forwarded&before=2026-02-29T12:30Z&limit=1.5`, 400],
    [`${list}?view=all&view=junk&limit=1&limit=2&cursor=a&cursor=b`, 400],
    [`${list}?cursor=not-a-cursor`, 400],
    [`${list}?cursor=WyJ0aW1lIixudWxsXQ`, 400],
    [`${list}?filter=attachment;forwarded`, 400],
    [`${list}?after=2026-12-03T10:00Z&limit=0x2`, 200],
    [`${list}?limit=1e2`, 200]
  );
  return Promise.all(checks.map(async ([path, status]) => {
    const response = await app.inject({ method: "GET", url: path, headers });
    assert.equal(response.statusCode, status, response.body);
    return { path, status: response.statusCode, body: response.json() };
  }));
}

function snapshot(raw) {
  return {
    meta: raw.prepare("SELECT key, hex(value) AS value FROM meta ORDER BY key").all(),
    accounts: raw.prepare("SELECT id, email_hash, hex(config_enc), hex(credential_enc), created_at, updated_at FROM accounts ORDER BY id").all(),
    folders: raw.prepare("SELECT account_id, kind, hex(path_enc), uid_validity, synced_at FROM folders ORDER BY account_id, kind").all(),
    messages: raw.prepare(`SELECT id, account_id, folder_kind, hex(mailbox_path_enc), uid, uid_validity,
      is_read, display_time, has_attachments, hex(content_enc), created_at, updated_at FROM messages ORDER BY id`).all()
  };
}

function useV1Schema(db) {
  const stored = db.getAccount(db.listAccounts()[0].id);
  db.raw.prepare("UPDATE accounts SET config_enc = ? WHERE id = ?")
    .run(db.crypto.encrypt({ email: stored.email, imap: stored.imap }), stored.id);
  db.raw.exec(`
    ALTER TABLE settings DROP COLUMN poll_interval_seconds;
    ALTER TABLE settings DROP COLUMN page_size;
    ALTER TABLE settings DROP COLUMN max_concurrent_downloads;
    ALTER TABLE settings DROP COLUMN max_attachment_size_mb;
    ALTER TABLE settings DROP COLUMN auto_load_remote_images;
    ALTER TABLE settings DROP COLUMN remote_image_allowlist_enc;
    ALTER TABLE settings DROP COLUMN default_sender_name_enc;
    ALTER TABLE accounts DROP COLUMN sync_mode;
    ALTER TABLE accounts DROP COLUMN sort_order;
    PRAGMA user_version = 1;
  `);
}

function useLegacyMailboxSchema(raw) {
  raw.exec(`
    DELETE FROM folders WHERE kind = 'custom';
    INSERT INTO folders(account_id, mailbox_key, kind, path_enc, uid_validity, synced_at)
      SELECT account_id, mailbox_key, 'inbox', mailbox_path_enc, uid_validity, display_time FROM messages WHERE id = 'node-z';
    DROP INDEX messages_list_idx;
    DROP INDEX messages_account_idx;
    DROP INDEX messages_view_idx;
    ALTER TABLE folders RENAME TO folders_current;
    ALTER TABLE messages RENAME TO messages_current;
    CREATE TABLE folders (
      account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
      kind TEXT NOT NULL CHECK (kind IN ('inbox', 'junk')),
      path_enc BLOB NOT NULL, uid_validity TEXT NOT NULL, synced_at TEXT NOT NULL,
      PRIMARY KEY (account_id, kind)
    );
    INSERT INTO folders SELECT account_id, kind, path_enc, uid_validity, synced_at FROM folders_current;
    CREATE TABLE messages (
      id TEXT PRIMARY KEY, account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
      folder_kind TEXT NOT NULL CHECK (folder_kind IN ('inbox', 'junk')),
      mailbox_path_enc BLOB NOT NULL, uid INTEGER NOT NULL, uid_validity TEXT NOT NULL,
      is_read INTEGER NOT NULL DEFAULT 0, display_time TEXT NOT NULL, has_attachments INTEGER NOT NULL DEFAULT 0,
      content_enc BLOB NOT NULL, created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
      UNIQUE(account_id, folder_kind, uid_validity, uid)
    );
    INSERT INTO messages SELECT id, account_id, folder_kind, mailbox_path_enc, uid, uid_validity,
      is_read, display_time, has_attachments, content_enc, created_at, updated_at FROM messages_current;
    DROP TABLE folders_current;
    DROP TABLE messages_current;
  `);
}

function verify() {
  const raw = new Database(path, { readonly: true, fileMustExist: true });
  try {
    assert.equal(raw.pragma("user_version", { simple: true }), 9);
    assert.equal(raw.pragma("journal_mode", { simple: true }), "wal");
    assert.deepEqual(raw.pragma("foreign_key_check"), []);
    for (const table of ["accounts", "settings", "folders", "messages"]) {
      assert.ok(raw.pragma(`table_info(${table})`).length > 0);
    }
  } finally {
    raw.close();
  }
  const db = new AppDatabase(path, token);
  try {
    const settings = db.getSettings();
    if (db.listAccounts().length) {
      const passwords = Object.fromEntries(db.listAccounts().map((account) => [account.email, db.getAccount(account.id).password]));
      assert.deepEqual(passwords, { "fixture@gmail.com": "fixture-password", "other@qq.com": "other-password" });
      assert.equal(db.getAttachmentTransport("node-z", "receipt").mailboxPath, mailboxPath);
      assert.equal(db.getAttachmentTransport("node-z", "receipt").attachment.part, "2.1");
      for (const row of db.raw.prepare("SELECT mailbox_key, mailbox_path_enc FROM messages").all()) {
        assert.equal(row.mailbox_key, db.mailboxKey(db.crypto.decrypt(row.mailbox_path_enc)));
      }
      for (const row of db.raw.prepare("SELECT mailbox_key, path_enc FROM folders").all()) {
        assert.equal(row.mailbox_key, db.mailboxKey(db.crypto.decrypt(row.path_enc)));
      }
    }
    return { data: snapshot(db.raw), settings };
  } finally {
    db.close();
  }
}

async function configReference(db, app) {
  const [account, other] = db.listAccounts();
  const accountPath = `/api/v1/accounts/${account.id}`;
  db.updateSyncFolders(account.id, [{ path: mailboxPath, mode: "polling" }]);
  db.setAccountStatus(account.id, "warning", "Synthetic sync warning", true);
  db.setAccountSyncMode(account.id, "polling");
  db.setAccountStatus(other.id, "warning", "Second synthetic sync warning", true);
  db.setAccountSyncMode(other.id, "idle");
  const checks = [
    ["GET", "/api/v1/accounts", undefined, 200],
    ["GET", "/api/v1/settings", undefined, 200],
    ["POST", "/api/v1/accounts", { email: "wrong", password: "", aliases: [null, "wrong"], imap: { provider: null, secure: "true" }, smtp: { host: " " } }, 400],
    ["POST", "/api/v1/accounts", { email: "user@example.com", password: "synthetic" }, 400],
    ["POST", "/api/v1/accounts", { email: "user@example.com", password: "synthetic", imap: { host: "imap.example.com" }, smtp: {} }, 400],
    ["POST", "/api/v1/accounts", { email: "FIXTURE@gmail.com", password: "synthetic" }, 409],
    ["PATCH", accountPath, { email: "OTHER@QQ.com" }, 409],
    ["PATCH", accountPath, { aliases: ["Alias@example.com", "alias@example.com"] }, 400],
    ["PATCH", accountPath, { aliases: ["fixture@gmail.com"] }, 400],
    ["PATCH", accountPath, { imap: null, smtp: false, defaultSenderName: "a\nb" }, 400],
    ["PATCH", accountPath, { ignored: true }, 400],
    ["PATCH", "/api/v1/accounts/missing", { ignored: true }, 404],
    ["PUT", "/api/v1/accounts/order", { accountIds: [account.id, account.id] }, 400],
    ["PUT", "/api/v1/accounts/order", { accountIds: ["bad", "bad"] }, 400],
    ["PUT", "/api/v1/accounts/order", { accountIds: [account.id, "bad", null] }, 400],
    ["PUT", "/api/v1/accounts/order", { accountIds: [account.id] }, 400],
    ["PATCH", "/api/v1/settings", { maxMessagesPerAccount: 0, pageSize: 10.5, remoteImageAllowlist: ["invalid"], defaultSenderName: null }, 400],
    ["PATCH", "/api/v1/settings", { ignored: true }, 400],
    ["PATCH", "/api/v1/settings", null, 400]
  ];
  const responses = [];
  for (const [method, path, input, status] of checks) {
    const payload = input === undefined ? undefined : JSON.stringify(input);
    const response = await app.inject({ method, url: path, headers: payload === undefined ? headers : { ...headers, "content-type": "application/json" }, payload });
    assert.equal(response.statusCode, status, response.body);
    responses.push({ method, path, payload, status, body: response.json() });
  }
  return responses;
}

async function runtimeReference(db, app) {
  const [account, other] = db.listAccounts();
  const localIMAP = { provider: "custom", host: "127.0.0.1", port: Number(process.env.EMAIL2API_TEST_IMAP_PORT), secure: true };
  const localSMTP = { host: "127.0.0.1", port: Number(process.env.EMAIL2API_TEST_SMTP_PORT), secure: true };
  db.updateAccount(account.id, { imap: localIMAP, smtp: localSMTP });
  db.updateAccount(other.id, { imap: localIMAP, smtp: localSMTP });
  await db.raw.backup(path + ".go");

  const accountPath = "/accounts/" + account.id;
  const upload = JSON.stringify({ accountId: account.id, fromAddress: account.email, to: ["recipient@example.test"], subject: "Fixture", html: "<p>Fixture</p>" });
  const multipart = "--fixture\r\nContent-Disposition: form-data; name=\"message\"\r\n\r\n" + upload + "\r\n--fixture--\r\n";
  const checks = [
    ["POST", "/auth/verify", 200],
    ["GET", "/accounts", 200],
    ["PUT", "/accounts/order", 200, { accountIds: [other.id, account.id] }],
    ["PATCH", accountPath, 200, { defaultSenderName: " Sender " }],
    ["POST", accountPath + "/test", 200],
    ["GET", accountPath + "/mailboxes", 200],
    ["PUT", accountPath + "/sync-folders", 200, { folders: [{ path: "Receipts", mode: "polling" }] }],
    ["POST", accountPath + "/smtp/test", 502],
    ["POST", "/messages/send", 502, multipart, "multipart/form-data; boundary=fixture"],
    ["GET", "/messages?limit=1", 200],
    ["GET", "/messages/node-old", 200],
    ["GET", "/messages/node-old/attachments/missing", 404],
    ["PATCH", "/messages/missing/read", 404, { read: true }],
    ["POST", "/accounts/missing/messages/read-all", 404],
    ["GET", "/settings", 200],
    ["PATCH", "/settings", 200, { pageSize: 42, remoteImageAllowlist: [" Gallery@Example.test "] }],
    ["POST", "/accounts", 201, { email: "new@example.test", password: "fixture-password", imap: localIMAP }],
    ["DELETE", "/accounts/" + other.id, 204],
    ["POST", accountPath + "/sync", 202],
  ];
  const eventsPath = "/api/v1/events?accountId=" + account.id;
  const responses = [await runtimeEvents(app, eventsPath)];
  for (const [method, route, status, input, contentType = input === undefined ? undefined : "application/json"] of checks) {
    const path = "/api/v1" + route;
    const payload = input === undefined || typeof input === "string" ? input : JSON.stringify(input);
    const unauthorized = await app.inject({ method, url: path });
    assert.equal(unauthorized.statusCode, 401, path);
    const response = await app.inject({ method, url: path, headers: contentType ? { ...headers, "content-type": contentType } : headers, payload });
    assert.equal(response.statusCode, status, method + " " + path + " " + response.body);
    const body = status === 204 ? null : response.json();
    responses.push({ method, path, payload, contentType, status, body, unauthorized: unauthorized.json() });
  }
  // Let the fixture connections finish failing before ImapFlow cancels them on close.
  const deadline = Date.now() + 5000;
  for (;;) {
    const response = await app.inject({ method: "GET", url: "/api/v1/accounts", headers });
    if (response.json().every(({ status }) => status !== "connecting" && status !== "pending")) break;
    assert.ok(Date.now() < deadline, "loopback account workers did not settle");
    await delay(10);
  }
  return responses;
}

async function runtimeEvents(app, path) {
  const method = "GET";
  const denied = await app.inject({ method, url: path });
  assert.equal(denied.statusCode, 401);
  const url = await app.listen({ host: "127.0.0.1", port: 0 });
  const response = await fetch(url + path, { headers, signal: AbortSignal.timeout(5000) });
  assert.equal(response.status, 200);
  const reader = response.body.pipeThrough(new TextDecoderStream()).getReader();
  let frames = "";
  try {
    while (!frames.includes(": ping\n\n")) {
      const { value, done } = await reader.read();
      assert.ok(!done, "SSE reached EOF before the heartbeat");
      frames += value;
    }
  } finally {
    await reader.cancel();
  }
  const ready = /^id: ([0-9a-f-]{36}):[1-9]\d*\nevent: ready\ndata: (.+)\n\n: ping\n\n/.exec(frames);
  assert.ok(ready, frames);
  const data = JSON.parse(ready[2]);
  assert.equal(new Date(data.serverTime).toISOString(), data.serverTime);
  data.serverTime = "<time>";
  return { method, path, status: response.status, body: data, unauthorized: denied.json(), headers: Object.fromEntries(
    ["content-type", "cache-control", "connection", "x-accel-buffering"].map((header) => [header, response.headers.get(header)])
  ) };
}

function verifyGoConfigAndWrite() {
  const db = new AppDatabase(path, token);
  try {
    assert.deepEqual(db.raw.pragma("foreign_key_check"), []);
    const [custom, original] = db.listAccounts();
    assert.equal(db.listAccounts().length, 2);
    assert.equal(custom.email, "custom@example.net");
    assert.deepEqual(custom.imap, { provider: "custom", host: "imap.example.net", port: 143, secure: false });
    assert.deepEqual(custom.smtp, { host: "smtp.example.net", port: 587, secure: false });
    assert.equal(db.getAccount(custom.id).password, "  rotated-\u6388\u6743\u7801  ");
    assert.throws(() => db.createAccount({ email: "CUSTOM@example.net", password: "duplicate", imap: custom.imap }), { code: "SQLITE_CONSTRAINT_UNIQUE" });
    const account = db.getAccount(original.id);
    assert.equal(account.email, "fixture@gmail.com");
    assert.equal(account.password, "fixture-password");
    assert.deepEqual(account.aliases, ["operations@example.net"]);
    assert.equal(account.defaultSenderName, null);
    assert.deepEqual(account.syncFolders, [{ path: mailboxPath, mode: "polling" }]);
    assert.equal(original.status, "warning");
    assert.equal(original.syncMode, "polling");
    assert.equal(original.lastError, "Synthetic sync warning");
    assert.equal(original.messageCount, 1);
    assert.equal(original.unreadCount, 0);
    assert.deepEqual(db.listMessages({ view: "all", limit: 10 }).items.map(({ id }) => id), ["node-a"]);
    assert.deepEqual(db.getSettings(), {
      maxMessagesPerAccount: 1, pollIntervalSeconds: 40, pageSize: 20, maxConcurrentDownloads: 3, maxAttachmentSizeMb: 100,
      autoLoadRemoteImages: true, remoteImageAllowlist: ["gallery@example.net"], defaultSenderName: "Go sender"
    });
    db.updateAccount(custom.id, { aliases: ["rollback@example.net"] });
    return { accountId: custom.id, settings: db.updateSettings({ pageSize: 55, remoteImageAllowlist: [] }).settings };
  } finally {
    db.close();
  }
}

if (mode === "verify") {
  process.stdout.write(JSON.stringify(verify()));
} else if (mode === "read-synced") {
  const db = new AppDatabase(path, token);
  try {
    const [summary] = db.listMessages({ view: "all", limit: 10 }).items;
    const detail = db.getMessage(summary.id);
    const transport = db.getAttachmentTransport(summary.id, detail.attachments[0].id);
    assert.equal(transport.mailboxPath, "INBOX");
    assert.equal(transport.uid, 43);
    assert.equal(transport.uidValidity, "8");
    assert.equal(transport.attachment.part, "3");
    assert.equal(transport.attachment.encoding, "base64");
    process.stdout.write(JSON.stringify(detail));
  } finally {
    db.close();
  }
} else if (mode === "config-verify-and-write") {
  process.stdout.write(JSON.stringify(verifyGoConfigAndWrite()));
} else if (["tamper-key", "tamper-message", "tamper-path"].includes(mode)) {
  const raw = new Database(path, { fileMustExist: true });
  try {
    const statements = {
      "tamper-key": "UPDATE meta SET value = zeroblob(length(value)) WHERE key = 'key_check'",
      "tamper-message": "UPDATE messages SET content_enc = zeroblob(length(content_enc)) WHERE id = 'node-z'",
      "tamper-path": "UPDATE messages SET mailbox_path_enc = zeroblob(length(mailbox_path_enc)) WHERE id = 'node-z'"
    };
    raw.exec(statements[mode]);
  } finally {
    raw.close();
  }
} else {
  assert.ok(["seed", "v1", "legacy-mailboxes", "wal-snapshot", "config-seed", "runtime-parity"].includes(mode));
  const fromWAL = mode === "wal-snapshot";
  const sourcePath = fromWAL ? path + ".source" : path;
  const db = new AppDatabase(sourcePath, token);
  try {
    // Start with an empty account list so the Node reference never connects to IMAP.
    const app = await buildApp({ token, webDistPath: path + ".unused" }, { db, eventHeartbeatMs: 15 });
    try {
      const responses = await seed(db, app);
      if (mode === "runtime-parity") {
        process.stdout.write(JSON.stringify({ responses: await runtimeReference(db, app) }));
      } else {
        if (mode === "config-seed") responses.push(...await configReference(db, app));
        if (mode === "v1" || mode === "legacy-mailboxes") useV1Schema(db);
        if (mode === "legacy-mailboxes") useLegacyMailboxSchema(db.raw);
        if (fromWAL) {
          copyFileSync(sourcePath, path);
          copyFileSync(sourcePath + "-wal", path + "-wal");
        }
        process.stdout.write(JSON.stringify({ responses, data: snapshot(db.raw) }));
      }
    } finally {
      await app.close();
    }
  } finally {
    db.close();
  }
}
