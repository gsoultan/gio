// gio admin console. Plain JavaScript, no build step.
// Bucket and object calls go to /api/s3/..., which the server hands to its
// S3 handler as the signed-in user, so responses are ordinary S3 XML.
"use strict";

const CSRF = { "X-Gio-Console": "1" };
const state = { me: null, route: "buckets", bucket: "", prefix: "", tab: "objects", showVersions: false };

// ---------- helpers ----------

function h(tag, attrs, ...kids) {
  const el = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (v === false || v == null) continue;
    if (k.startsWith("on")) el.addEventListener(k.slice(2), v);
    else if (k === "class") el.className = v;
    else if (v === true) el.setAttribute(k, "");
    else el.setAttribute(k, v);
  }
  for (const kid of kids.flat()) {
    if (kid == null || kid === false) continue;
    el.append(kid instanceof Node ? kid : String(kid));
  }
  return el;
}

function fmtBytes(n) {
  if (n == null) return "";
  const u = ["B", "KiB", "MiB", "GiB", "TiB", "PiB"];
  let i = 0;
  while (n >= 1024 && i < u.length - 1) { n /= 1024; i++; }
  return (i ? n.toFixed(n < 10 ? 1 : 0) : n) + " " + u[i];
}

function fmtDate(s) {
  if (!s) return "";
  const d = new Date(s);
  return isNaN(d) ? s : d.toLocaleString();
}

function fmtDuration(ms) {
  const s = Math.floor(ms / 1000), d = Math.floor(s / 86400), hr = Math.floor(s % 86400 / 3600), m = Math.floor(s % 3600 / 60);
  return d ? `${d}d ${hr}h` : hr ? `${hr}h ${m}m` : `${m}m`;
}

let toastTimer;
function toast(msg, isError) {
  document.querySelector(".toast")?.remove();
  const t = h("div", { class: "toast" + (isError ? " error" : ""), role: "status" }, msg);
  document.body.append(t);
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => t.remove(), isError ? 7000 : 3500);
}

function encodeKey(key) {
  return key.split("/").map(encodeURIComponent).join("/");
}

function s3url(bucket, key, query) {
  let u = "/api/s3/" + encodeURIComponent(bucket);
  if (key) u += "/" + encodeKey(key);
  if (query) u += "?" + query;
  return u;
}

class S3Error extends Error {
  constructor(status, code, message) { super(message || code || ("HTTP " + status)); this.status = status; this.code = code; }
}

async function api(path, opts = {}) {
  const res = await fetch(path, { credentials: "same-origin", ...opts, headers: { ...CSRF, ...(opts.headers || {}) } });
  if (res.status === 401) { state.me = null; render(); throw new Error("Your session ended. Sign in again."); }
  if (!res.ok) {
    let msg = "HTTP " + res.status;
    try { msg = (await res.json()).error || msg; } catch (_) {}
    throw new Error(msg);
  }
  return res.status === 204 ? null : res.json();
}

// s3 calls the S3 API and returns the parsed XML document, or null.
async function s3(method, bucket, key, query, body, headers) {
  const res = await fetch(s3url(bucket, key, query), { method, body, credentials: "same-origin", headers: { ...CSRF, ...(headers || {}) } });
  if (res.status === 401) { state.me = null; render(); throw new Error("Your session ended. Sign in again."); }
  const text = res.status === 204 || method === "HEAD" ? "" : await res.text();
  if (!res.ok) {
    let code = "", message = "";
    if (text.startsWith("<?xml") || text.startsWith("<Error")) {
      const doc = new DOMParser().parseFromString(text, "application/xml");
      code = doc.querySelector("Code")?.textContent || "";
      message = doc.querySelector("Message")?.textContent || "";
    }
    throw new S3Error(res.status, code, message ? `${message} (${code})` : code);
  }
  if (!text) return null;
  if (res.headers.get("Content-Type")?.includes("json")) return text;
  return new DOMParser().parseFromString(text, "application/xml");
}

const txt = (el, sel) => el.querySelector(sel)?.textContent ?? "";

function fail(err) { toast(err.message || String(err), true); }

// ---------- routing ----------

function go(route, extra = {}) {
  Object.assign(state, { route, ...extra });
  const parts = [route];
  if (state.route === "bucket") parts.push(encodeURIComponent(state.bucket), state.tab, encodeURIComponent(state.prefix));
  history.replaceState(null, "", "#" + parts.join("/"));
  render();
}

function readHash() {
  if (location.hash.startsWith("#sso-error=")) {
    state.ssoError = decodeURIComponent(location.hash.slice("#sso-error=".length).replace(/\+/g, " "));
    history.replaceState(null, "", location.pathname);
    return;
  }
  const [route, bucket, tab, prefix] = location.hash.slice(1).split("/");
  if (route === "bucket" && bucket) Object.assign(state, { route, bucket: decodeURIComponent(bucket), tab: tab || "objects", prefix: decodeURIComponent(prefix || "") });
  else if (["buckets", "users", "server"].includes(route)) state.route = route;
}

// ---------- views ----------

async function render() {
  const app = document.getElementById("app");
  if (!state.me) {
    app.replaceChildren(loginView());
    return;
  }
  const main = h("main", {});
  app.replaceChildren(h("div", { class: "shell" }, sidebar(), main));
  try {
    if (state.route === "bucket") await bucketView(main);
    else if (state.route === "users" && state.me.admin) await usersView(main);
    else if (state.route === "server") await serverView(main);
    else await bucketsView(main);
  } catch (err) {
    main.append(h("p", { class: "error-text" }, err.message));
  }
}

function loginView() {
  // A failed single sign-on comes back as #sso-error=; it stays shown
  // until the next sign-in attempt.
  const err = h("p", { class: "error-text", role: "alert" }, state.ssoError || "");
  const sso = h("div", { class: "sso" });
  api("/api/oidc").then((cfg) => {
    if (!cfg.enabled) return;
    sso.append(
      h("button", { class: "primary", type: "button", onclick: () => { location.href = "/api/oidc/login"; } }, `Sign in with ${cfg.name}`),
      h("div", { class: "or" }, "or use an access key"));
  }).catch(() => {});
  const ak = h("input", { type: "text", name: "accessKey", autocomplete: "username", required: true, autofocus: true });
  const sk = h("input", { type: "password", name: "secretKey", autocomplete: "current-password", required: true });
  const btn = h("button", { class: "primary", type: "submit" }, "Sign in");
  return h("form", {
    class: "login",
    onsubmit: async (e) => {
      e.preventDefault();
      btn.disabled = true;
      err.textContent = state.ssoError = "";
      try {
        state.me = await api("/api/login", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ accessKey: ak.value.trim(), secretKey: sk.value }) });
        render();
      } catch (e2) {
        err.textContent = e2.message;
        btn.disabled = false;
      }
    },
  },
    h("h1", {}, "gio console"),
    h("p", {}, "Sign in with an access key and secret key."),
    sso,
    h("label", {}, "Access key", ak),
    h("label", {}, "Secret key", sk),
    btn, err);
}

function sidebar() {
  const link = (route, label) => h("a", { class: "nav" + (state.route === route || (route === "buckets" && state.route === "bucket") ? " active" : ""), href: "#" + route, onclick: (e) => { e.preventDefault(); go(route); } }, label);
  return h("nav", { class: "side", "aria-label": "Main" },
    h("div", { class: "brand" }, h("span", { class: "logo", "aria-hidden": "true" }, "g"), "gio"),
    link("buckets", "Buckets"),
    state.me.admin && link("users", "Access keys"),
    link("server", "Server"),
    h("div", { class: "who" },
      h("div", {}, "Signed in as"),
      h("div", { class: "mono" }, state.me.accessKey.replace(/^oidc:/, "")),
      state.me.role && h("div", {}, "as role ", h("span", { class: "mono" }, state.me.role.split("/").pop())),
      state.me.admin && h("span", { class: "badge" }, "admin"),
      h("div", {}, h("button", { onclick: async () => { await api("/api/logout", { method: "POST" }).catch(() => {}); state.me = null; render(); } }, "Sign out"))));
}

async function bucketsView(main) {
  const ov = await api("/api/overview");
  const nameIn = h("input", { type: "text", placeholder: "new-bucket-name", "aria-label": "New bucket name", pattern: "[a-z0-9][a-z0-9.\\-]{1,61}[a-z0-9]" });
  const create = h("form", {
    class: "row",
    onsubmit: async (e) => {
      e.preventDefault();
      const name = nameIn.value.trim();
      if (!name) return;
      try {
        await s3("PUT", name);
        toast(`Created bucket ${name}`);
        go("bucket", { bucket: name, prefix: "", tab: "objects" });
      } catch (err) { fail(err); }
    },
  }, nameIn, h("button", { class: "primary", type: "submit" }, "Create bucket"));

  main.append(h("div", { class: "head" }, h("h2", {}, "Buckets"), h("span", { class: "spacer" }), create));
  if (!ov.buckets.length) {
    main.append(h("div", { class: "card" }, h("div", { class: "empty" }, "No buckets yet. Create one to start uploading.")));
    return;
  }
  const rows = ov.buckets.map((b) => h("tr", {},
    h("td", {}, h("a", { href: "#", onclick: (e) => { e.preventDefault(); go("bucket", { bucket: b.name, prefix: "", tab: "objects" }); } }, b.name),
      b.versioning === "Enabled" && h("span", { class: "badge ok" }, "versioned"),
      b.versioning === "Suspended" && h("span", { class: "badge warn" }, "versioning suspended"),
      b.encryption && h("span", { class: "badge" }, "encrypted"),
      b.policy && h("span", { class: "badge" }, "policy"),
      b.lifecycle && h("span", { class: "badge" }, "lifecycle")),
    h("td", { class: "num" }, b.objects.toLocaleString() + (b.partial ? "+" : "")),
    h("td", { class: "num" }, fmtBytes(b.bytes)),
    h("td", {}, fmtDate(b.created))));
  main.append(h("div", { class: "card" }, h("table", {},
    h("thead", {}, h("tr", {}, h("th", {}, "Name"), h("th", { class: "num" }, "Objects"), h("th", { class: "num" }, "Size"), h("th", {}, "Created"))),
    h("tbody", {}, rows))));
}

async function bucketView(main) {
  const b = state.bucket;
  const crumbs = h("div", { class: "crumbs" }, h("a", { href: "#buckets", onclick: (e) => { e.preventDefault(); go("buckets"); } }, "Buckets"), " / ");
  main.append(crumbs, h("div", { class: "head" }, h("h2", {}, b)));
  const tabs = [["objects", "Objects"], ["settings", "Settings"], ["policy", "Policy"], ["lifecycle", "Lifecycle"]];
  main.append(h("div", { class: "tabs", role: "tablist" }, tabs.map(([id, label]) =>
    h("button", { role: "tab", "aria-selected": String(state.tab === id), class: state.tab === id ? "active" : "", onclick: () => go("bucket", { tab: id }) }, label))));
  const body = h("div", {});
  main.append(body);
  if (state.tab === "settings") return settingsTab(body);
  if (state.tab === "policy") return policyTab(body);
  if (state.tab === "lifecycle") return lifecycleTab(body);
  return objectsTab(body);
}

async function objectsTab(body) {
  const b = state.bucket, prefix = state.prefix;
  const ver = await s3("GET", b, "", "versioning");
  const versioned = txt(ver, "Status") !== "";

  // Breadcrumb inside the bucket.
  const path = h("div", { class: "crumbs" });
  const parts = prefix.split("/").filter(Boolean);
  path.append(h("a", { href: "#", onclick: (e) => { e.preventDefault(); go("bucket", { prefix: "" }); } }, b));
  parts.forEach((p, i) => {
    const to = parts.slice(0, i + 1).join("/") + "/";
    path.append(" / ", h("a", { href: "#", onclick: (e) => { e.preventDefault(); go("bucket", { prefix: to }); } }, p));
  });

  const fileIn = h("input", { type: "file", multiple: true, hidden: true, onchange: () => upload(fileIn.files) });
  const progress = h("span", { class: "progress", "aria-live": "polite" });
  const toolbar = h("div", { class: "row mb" },
    path, h("span", { class: "spacer" }), progress,
    versioned && h("label", { class: "row" }, h("input", { type: "checkbox", checked: state.showVersions, onchange: (e) => { state.showVersions = e.target.checked; render(); } }), "Show versions"),
    h("button", { onclick: newFolder }, "New folder"),
    h("button", { class: "primary", onclick: () => fileIn.click() }, "Upload"), fileIn);
  body.append(toolbar);

  async function upload(files) {
    let i = 0;
    for (const f of files) {
      i++;
      progress.textContent = `Uploading ${i} of ${files.length}: ${f.name}`;
      try {
        await s3("PUT", b, prefix + f.name, "", f, { "Content-Type": f.type || "application/octet-stream" });
      } catch (err) { fail(err); }
    }
    progress.textContent = "";
    toast(`Uploaded ${files.length} file${files.length === 1 ? "" : "s"}`);
    render();
  }
  async function newFolder() {
    const name = prompt("Folder name");
    if (!name) return;
    try {
      await s3("PUT", b, prefix + name.replace(/\/+$/, "") + "/", "", "");
      render();
    } catch (err) { fail(err); }
  }

  const tbody = h("tbody", {});
  const table = h("table", {}, h("thead", {}, h("tr", {}, h("th", {}, "Name"), h("th", { class: "num" }, "Size"), h("th", {}, "Last modified"), h("th", {}))), tbody);
  const card = h("div", { class: "card" }, table);
  body.append(card);

  const more = h("button", { hidden: true }, "Load more");
  body.append(h("div", { class: "row mt" }, more));

  const folderRow = (p) => h("tr", {},
    h("td", {}, h("a", { href: "#", onclick: (e) => { e.preventDefault(); go("bucket", { prefix: p }); } }, "📁 " + p.slice(prefix.length))),
    h("td", {}), h("td", {}), h("td", {}));

  const download = (key, versionId) => {
    let q = "response-content-disposition=" + encodeURIComponent("attachment; filename=\"" + key.split("/").pop().replace(/"/g, "") + "\"");
    if (versionId) q += "&versionId=" + encodeURIComponent(versionId);
    return h("a", { href: s3url(b, key, q) }, "Download");
  };

  if (!state.showVersions) {
    let token = "";
    async function page() {
      let q = "list-type=2&delimiter=%2F&max-keys=200&prefix=" + encodeURIComponent(prefix);
      if (token) q += "&continuation-token=" + encodeURIComponent(token);
      const doc = await s3("GET", b, "", q);
      for (const cp of doc.querySelectorAll("CommonPrefixes")) tbody.append(folderRow(txt(cp, "Prefix")));
      for (const c of doc.querySelectorAll("Contents")) {
        const key = txt(c, "Key");
        if (key === prefix) continue;
        tbody.append(h("tr", {},
          h("td", {}, key.slice(prefix.length)),
          h("td", { class: "num" }, fmtBytes(+txt(c, "Size"))),
          h("td", {}, fmtDate(txt(c, "LastModified"))),
          h("td", { class: "actions" }, download(key), " ",
            h("button", { class: "link danger", onclick: () => del(key) }, "Delete"))));
      }
      token = txt(doc, "NextContinuationToken");
      more.hidden = txt(doc, "IsTruncated") !== "true";
      if (!tbody.children.length) card.replaceChildren(h("div", { class: "empty" }, prefix ? "This folder is empty." : "This bucket is empty. Upload files to get started."));
    }
    async function del(key) {
      const what = versioned ? `Delete ${key}? Versioning is on, so this adds a delete marker and older versions stay recoverable.` : `Delete ${key}? This cannot be undone.`;
      if (!confirm(what)) return;
      try { await s3("DELETE", b, key); toast(`Deleted ${key}`); render(); } catch (err) { fail(err); }
    }
    more.onclick = () => page().catch(fail);
    await page();
  } else {
    let km = "", vm = "";
    async function page() {
      let q = "versions&delimiter=%2F&max-keys=200&prefix=" + encodeURIComponent(prefix);
      if (km) q += "&key-marker=" + encodeURIComponent(km) + "&version-id-marker=" + encodeURIComponent(vm);
      const doc = await s3("GET", b, "", q);
      for (const cp of doc.querySelectorAll("CommonPrefixes")) tbody.append(folderRow(txt(cp, "Prefix")));
      for (const v of doc.documentElement.children) {
        if (v.tagName !== "Version" && v.tagName !== "DeleteMarker") continue;
        const key = txt(v, "Key"), id = txt(v, "VersionId"), latest = txt(v, "IsLatest") === "true", marker = v.tagName === "DeleteMarker";
        tbody.append(h("tr", { class: latest ? "" : "sub" },
          h("td", {}, key.slice(prefix.length),
            latest && h("span", { class: "badge ok" }, "latest"),
            marker && h("span", { class: "badge danger" }, "delete marker"),
            h("div", { class: "mono progress" }, id)),
          h("td", { class: "num" }, marker ? "" : fmtBytes(+txt(v, "Size"))),
          h("td", {}, fmtDate(txt(v, "LastModified"))),
          h("td", { class: "actions" }, !marker && download(key, id), " ",
            h("button", { class: "link danger", onclick: () => delVersion(key, id, marker) }, marker ? "Remove marker" : "Delete version"))));
      }
      km = txt(doc, "NextKeyMarker");
      vm = txt(doc, "NextVersionIdMarker");
      more.hidden = txt(doc, "IsTruncated") !== "true";
      if (!tbody.children.length) card.replaceChildren(h("div", { class: "empty" }, "No versions here."));
    }
    async function delVersion(key, id, marker) {
      const what = marker ? `Remove this delete marker? ${key} becomes visible again.` : `Permanently delete version ${id} of ${key}? This cannot be undone.`;
      if (!confirm(what)) return;
      try { await s3("DELETE", b, key, "versionId=" + encodeURIComponent(id)); render(); } catch (err) { fail(err); }
    }
    more.onclick = () => page().catch(fail);
    await page();
  }
}

async function settingsTab(body) {
  const b = state.bucket;
  const ver = await s3("GET", b, "", "versioning");
  const status = txt(ver, "Status") || "Off";
  let enc = "";
  try { enc = txt(await s3("GET", b, "", "encryption"), "SSEAlgorithm"); } catch (err) { if (err.status !== 404) throw err; }

  const setVersioning = async (s) => {
    try {
      await s3("PUT", b, "", "versioning", `<VersioningConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Status>${s}</Status></VersioningConfiguration>`);
      toast(`Versioning ${s.toLowerCase()}`);
      render();
    } catch (err) { fail(err); }
  };
  body.append(h("div", { class: "card" }, h("div", { class: "body" },
    h("h3", {}, "Versioning ", h("span", { class: "badge" + (status === "Enabled" ? " ok" : "") }, status)),
    h("p", { class: "hint" }, "With versioning on, overwrites and deletes keep the previous versions. Once enabled, versioning can be suspended but not turned off."),
    h("div", { class: "row" },
      h("button", { class: "primary", disabled: status === "Enabled", onclick: () => setVersioning("Enabled") }, "Enable"),
      h("button", { disabled: status !== "Enabled", onclick: () => setVersioning("Suspended") }, "Suspend")))));

  const sel = h("select", { "aria-label": "Default encryption" },
    h("option", { value: "", selected: !enc }, "None"),
    h("option", { value: "AES256", selected: enc === "AES256" }, "SSE-S3 (AES-256, server-managed keys)"));
  body.append(h("div", { class: "card" }, h("div", { class: "body" },
    h("h3", {}, "Default encryption"),
    h("p", { class: "hint" }, "New objects are encrypted at rest unless the upload asks for something else. Existing objects are not changed."),
    h("div", { class: "row" }, sel, h("button", {
      class: "primary", onclick: async () => {
        try {
          if (sel.value) await s3("PUT", b, "", "encryption", `<ServerSideEncryptionConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Rule><ApplyServerSideEncryptionByDefault><SSEAlgorithm>${sel.value}</SSEAlgorithm></ApplyServerSideEncryptionByDefault></Rule></ServerSideEncryptionConfiguration>`);
          else await s3("DELETE", b, "", "encryption");
          toast("Default encryption saved");
        } catch (err) { fail(err); }
      },
    }, "Save")))));

  body.append(h("div", { class: "card" }, h("div", { class: "body" },
    h("h3", {}, "Delete bucket"),
    h("p", { class: "hint" }, "Only an empty bucket can be deleted, including old versions and delete markers."),
    h("button", {
      class: "danger", onclick: async () => {
        if (!confirm(`Delete bucket ${b}?`)) return;
        try { await s3("DELETE", b); toast(`Deleted bucket ${b}`); go("buckets"); } catch (err) { fail(err); }
      },
    }, "Delete bucket"))));
}

function editorTab(body, opts) {
  const area = h("textarea", { spellcheck: "false", "aria-label": opts.title });
  const status = h("span", { class: "progress" });
  return {
    area, status,
    mount(text, exists) {
      area.value = text;
      status.textContent = exists ? "" : "Not set.";
      body.append(h("div", { class: "card" }, h("div", { class: "body" },
        h("h3", {}, opts.title),
        h("p", { class: "hint" }, opts.hint),
        h("div", { class: "row mb" }, opts.templates.map(([label, t]) => h("button", { onclick: () => { area.value = t(); } }, label))),
        area,
        h("div", { class: "row mt" },
          h("button", { class: "primary", onclick: () => opts.save(area.value).then(() => { toast("Saved"); render(); }).catch(fail) }, "Save"),
          h("button", { class: "danger", disabled: !exists, onclick: () => confirm("Remove it?") && opts.remove().then(() => { toast("Removed"); render(); }).catch(fail) }, "Remove"),
          status))));
    },
  };
}

async function policyTab(body) {
  const b = state.bucket;
  let doc = "", exists = true;
  try { doc = await s3("GET", b, "", "policy"); } catch (err) { if (err.status !== 404) throw err; exists = false; }
  if (doc) { try { doc = JSON.stringify(JSON.parse(doc), null, 2); } catch (_) {} }
  const ed = editorTab(body, {
    title: "Bucket policy",
    hint: "A JSON policy, as in Amazon S3. The bucket owner can do anything the policy does not explicitly deny. Anyone else, including anonymous visitors, needs an Allow.",
    templates: [
      ["Public read", () => JSON.stringify({ Version: "2012-10-17", Statement: [{ Sid: "PublicRead", Effect: "Allow", Principal: "*", Action: ["s3:GetObject"], Resource: [`arn:aws:s3:::${b}/*`] }] }, null, 2)],
      ["Public read for a prefix", () => JSON.stringify({ Version: "2012-10-17", Statement: [{ Sid: "PublicPrefix", Effect: "Allow", Principal: "*", Action: ["s3:GetObject"], Resource: [`arn:aws:s3:::${b}/public/*`] }] }, null, 2)],
      ["Require HTTPS", () => JSON.stringify({ Version: "2012-10-17", Statement: [{ Sid: "HTTPSOnly", Effect: "Deny", Principal: "*", Action: "s3:*", Resource: [`arn:aws:s3:::${b}`, `arn:aws:s3:::${b}/*`], Condition: { Bool: { "aws:SecureTransport": "false" } } }] }, null, 2)],
    ],
    save: (text) => s3("PUT", b, "", "policy", text, { "Content-Type": "application/json" }),
    remove: () => s3("DELETE", b, "", "policy"),
  });
  ed.mount(doc, exists);
}

async function lifecycleTab(body) {
  const b = state.bucket;
  let doc = "", exists = true;
  try { doc = new XMLSerializer().serializeToString(await s3("GET", b, "", "lifecycle")); } catch (err) { if (err.status !== 404) throw err; exists = false; }
  doc = doc.replace(/></g, ">\n<");
  const ed = editorTab(body, {
    title: "Lifecycle rules",
    hint: "An S3 LifecycleConfiguration document. gio applies expiration, noncurrent version expiration, expired delete marker cleanup and aborting incomplete multipart uploads. It runs once an hour by default.",
    templates: [
      ["Expire after 30 days", () => `<LifecycleConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
  <Rule>
    <ID>expire-30-days</ID>
    <Status>Enabled</Status>
    <Filter><Prefix>tmp/</Prefix></Filter>
    <Expiration><Days>30</Days></Expiration>
  </Rule>
</LifecycleConfiguration>`],
      ["Clean up old versions", () => `<LifecycleConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
  <Rule>
    <ID>old-versions</ID>
    <Status>Enabled</Status>
    <Filter><Prefix></Prefix></Filter>
    <NoncurrentVersionExpiration><NoncurrentDays>30</NoncurrentDays><NewerNoncurrentVersions>3</NewerNoncurrentVersions></NoncurrentVersionExpiration>
    <Expiration><ExpiredObjectDeleteMarker>true</ExpiredObjectDeleteMarker></Expiration>
  </Rule>
</LifecycleConfiguration>`],
      ["Abort stale uploads", () => `<LifecycleConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
  <Rule>
    <ID>abort-uploads</ID>
    <Status>Enabled</Status>
    <Filter><Prefix></Prefix></Filter>
    <AbortIncompleteMultipartUpload><DaysAfterInitiation>7</DaysAfterInitiation></AbortIncompleteMultipartUpload>
  </Rule>
</LifecycleConfiguration>`],
    ],
    save: (text) => s3("PUT", b, "", "lifecycle", text, { "Content-Type": "application/xml" }),
    remove: () => s3("DELETE", b, "", "lifecycle"),
  });
  ed.mount(doc, exists);
}

async function usersView(main) {
  const list = await api("/api/users");
  const owner = h("input", { type: "text", placeholder: "account (optional)", "aria-label": "Account name" });
  const admin = h("input", { type: "checkbox" });
  const result = h("div", {});
  main.append(h("div", { class: "head" }, h("h2", {}, "Access keys")));
  main.append(h("div", { class: "card" }, h("div", { class: "body" },
    h("h3", {}, "Create an access key"),
    h("p", { class: "hint" }, "Keys in the same account share buckets. Leave the account empty to give the key its own account. Admins can manage keys here."),
    h("div", { class: "row" }, owner, h("label", { class: "row" }, admin, "Admin"),
      h("button", {
        class: "primary", onclick: async () => {
          try {
            const k = await api("/api/users", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ owner: owner.value, admin: admin.checked }) });
            result.replaceChildren(h("div", { class: "secret" },
              h("strong", {}, "Copy the secret key now. It is not shown again."),
              h("div", {}, "Access key: ", h("span", { class: "mono" }, k.accessKey)),
              h("div", {}, "Secret key: ", h("span", { class: "mono" }, k.secretKey)),
              h("div", {}, "Account: ", h("span", { class: "mono" }, k.owner))));
            renderList(await api("/api/users"));
          } catch (err) { fail(err); }
        },
      }, "Create key")),
    result)));
  const card = h("div", { class: "card" });
  main.append(card);
  function renderList(keys) {
    card.replaceChildren(h("table", {},
      h("thead", {}, h("tr", {}, h("th", {}, "Access key"), h("th", {}, "Account"), h("th", {}, "Defined in"), h("th", {}))),
      h("tbody", {}, keys.map((k) => h("tr", {},
        h("td", { class: "mono" }, k.accessKey, k.admin && h("span", { class: "badge" }, "admin")),
        h("td", { class: "mono" }, k.owner),
        h("td", {}, { root: "Server root key", file: "Users file", console: "Console" }[k.source] || k.source),
        h("td", { class: "actions" }, k.source === "console" && k.accessKey !== state.me.accessKey && h("button", {
          class: "link danger", onclick: async () => {
            if (!confirm(`Delete access key ${k.accessKey}? Clients using it stop working at once.`)) return;
            try { await api("/api/users/" + encodeURIComponent(k.accessKey), { method: "DELETE" }); renderList(await api("/api/users")); } catch (err) { fail(err); }
          },
        }, "Delete")))))));
  }
  renderList(list);
}

async function serverView(main) {
  const ov = await api("/api/overview");
  const stat = (k, v) => h("div", { class: "stat" }, h("div", { class: "k" }, k), h("div", { class: "v" }, v));
  const mine = ov.buckets.reduce((a, b) => ({ o: a.o + b.objects, s: a.s + b.bytes }), { o: 0, s: 0 });
  main.append(h("div", { class: "head" }, h("h2", {}, "Server")));
  main.append(h("div", { class: "stats" },
    stat("Version", ov.version || "dev"),
    stat("Uptime", fmtDuration(Date.now() - new Date(ov.started))),
    stat("Region", ov.region),
    stat("Your buckets", ov.buckets.length),
    stat("Your objects", mine.o.toLocaleString()),
    stat("Your data", fmtBytes(mine.s)),
    state.me.admin && stat("All buckets", ov.allBuckets ?? 0),
    state.me.admin && stat("All objects", (ov.allObjects ?? 0).toLocaleString()),
    state.me.admin && stat("All data", fmtBytes(ov.allBytes ?? 0))));
  main.append(h("div", { class: "card" }, h("div", { class: "body" },
    h("h3", {}, "Connect a client"),
    h("p", { class: "hint" }, "Point any S3 SDK or the aws CLI at the S3 endpoint with path-style addressing, using an access key from this console."),
    h("pre", { class: "mono" }, `aws --endpoint-url ${ov.endpoint || "http://" + location.hostname + ":9000"} s3 ls`))));
}

// ---------- start ----------

window.addEventListener("hashchange", () => { readHash(); render(); });
(async () => {
  readHash();
  try { state.me = await api("/api/session"); } catch (_) { state.me = null; }
  render();
})();
