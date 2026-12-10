"use strict";
(() => {
  const $ = (id) => document.getElementById(id);
  const PAGE = 25;
  const POLL_MS = 20000;
  const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;
  const rtf = new Intl.DateTimeFormat("ja-JP", { hour: "2-digit", minute: "2-digit" });

  function el(tag, cls, text) {
    const e = document.createElement(tag);
    if (cls) e.className = cls;
    if (text != null) e.textContent = text;
    return e;
  }

  async function api(path) {
    const r = await fetch(path, { headers: { Accept: "application/json" } });
    if (r.status === 404) { const e = new Error("not found"); e.notFound = true; throw e; }
    if (!r.ok) throw new Error("HTTP " + r.status);
    return r.json();
  }

  function show(which) {
    for (const id of ["home", "profile", "settings", "about", "problem"]) $(id).hidden = id !== which;
  }

  function problem(h, p) {
    $("problem-h").textContent = h;
    $("problem-p").textContent = p;
    show("problem");
  }

  // ---- rows ----
  // Cover Art Archive candidates, best first: the exact image, the release's front, the release group's front.
  function coverUrls(tm, extra) {
    const m = tm.mbid_mapping || {}, ai = tm.additional_info || {};
    const ok = (v) => typeof v === "string" && UUID.test(v);
    const caa = "https://coverartarchive.org/";
    const urls = [];
    if (ok(m.caa_release_mbid) && Number.isInteger(m.caa_id)) urls.push(caa + "release/" + m.caa_release_mbid + "/" + m.caa_id + "-250.jpg");
    const rel = ok(m.release_mbid) ? m.release_mbid : ai.release_mbid;
    if (ok(rel)) urls.push(caa + "release/" + rel + "/front-250");
    const rg = ok(m.release_group_mbid) ? m.release_group_mbid : ai.release_group_mbid;
    if (ok(rg)) urls.push(caa + "release-group/" + rg + "/front-250");
    if (typeof extra === "string" && extra.startsWith("https://")) urls.push(extra); // cover from another source, for tracks MusicBrainz lacks
    return urls;
  }

  function coverFor(tm, extra) {
    const urls = coverUrls(tm, extra);
    const box = el("div", "cover");
    if (urls.length) {
      let i = 0;
      const img = new Image();
      img.alt = "";
      img.loading = "lazy";
      img.decoding = "async";
      img.referrerPolicy = "no-referrer";
      img.src = urls[0];
      // a missing image is a 404: try the next candidate, then give up quietly
      img.addEventListener("error", () => { if (++i < urls.length) img.src = urls[i]; else img.remove(); });
      box.append(img);
    }
    return box;
  }

  function linked(text, href) {
    if (!href) return document.createTextNode(text);
    const a = el("a", null, text);
    a.href = href;
    a.target = "_blank";
    a.rel = "noopener noreferrer";
    return a;
  }

  function textBlock(tm) {
    const m = tm.mbid_mapping || {};
    const box = el("div");
    const t = el("div", "t");
    t.append(linked(tm.track_name, UUID.test(m.recording_mbid || "") ? "https://musicbrainz.org/recording/" + m.recording_mbid : null));
    const a = el("div", "a");
    const am = m.artist_mbids && m.artist_mbids.length === 1 && UUID.test(m.artist_mbids[0]) ? "https://musicbrainz.org/artist/" + m.artist_mbids[0] : null;
    a.append(linked(tm.artist_name, am));
    box.append(t, a);
    if (tm.release_name) box.append(el("div", "r", tm.release_name));
    return box;
  }

  function listenRow(l) {
    const row = el("div", "row");
    row.append(coverFor(l.track_metadata, l.artwork_url), textBlock(l.track_metadata));
    const d = new Date(l.listened_at * 1000);
    const time = el("time", "when num", rtf.format(d));
    time.dateTime = d.toISOString();
    time.title = d.toLocaleString("ja-JP");
    row.append(time);
    return row;
  }

  function dayLabel(d) {
    const now = new Date();
    const mid = (x) => new Date(x.getFullYear(), x.getMonth(), x.getDate()).getTime();
    const diff = Math.round((mid(now) - mid(d)) / 86400000);
    if (diff === 0) return "今日";
    if (diff === 1) return "昨日";
    const o = { month: "long", day: "numeric", weekday: "short" };
    if (d.getFullYear() !== now.getFullYear()) o.year = "numeric";
    return d.toLocaleDateString("ja-JP", o);
  }

  function skeleton(n) {
    const f = document.createDocumentFragment();
    for (let i = 0; i < n; i++) {
      const row = el("div", "row sk");
      row.setAttribute("aria-hidden", "true");
      const t = el("div");
      t.append(el("div", "bar-a"), el("div", "bar-b"));
      row.append(el("div", "cover"), t);
      f.append(row);
    }
    return f;
  }

  function errorBox(msg, retry) {
    const box = el("div", "err");
    box.append(el("p", null, msg));
    const b = el("button", "btn btn-line", "再読み込み");
    b.type = "button";
    b.addEventListener("click", retry);
    box.append(b);
    return box;
  }

  // ---- profile ----
  function profile(name) {
    document.title = name + " - kiiteru";
    $("uname").textContent = name;
    show("profile");

    const u = "/1/user/" + encodeURIComponent(name);
    let items = [];
    let exhausted = false;
    let nowKey = "";
    let timer = 0;

    function renderList() {
      const list = $("list");
      list.replaceChildren();
      if (!items.length) {
        list.append(el("div", "empty", "まだ再生履歴がありません。"));
        $("more").hidden = true;
        return;
      }
      let last = "";
      for (const l of items) {
        const d = new Date(l.listened_at * 1000);
        const key = d.getFullYear() + "-" + d.getMonth() + "-" + d.getDate();
        if (key !== last) {
          last = key;
          list.append(el("h3", "day", dayLabel(d)));
        }
        list.append(listenRow(l));
      }
      $("more").hidden = exhausted;
    }

    function renderNow(listens) {
      const box = $("now");
      const l = listens[0];
      const key = l ? l.track_metadata.artist_name + "\u0000" + l.track_metadata.track_name + "\u0000" + (l.track_metadata.mbid_mapping ? "m" : "") : "";
      if (key === nowKey && box.childElementCount) return;
      nowKey = key;
      box.replaceChildren();
      if (!l) {
        box.append(el("div", "empty", "いま再生している曲はありません。"));
        return;
      }
      const row = el("div", "row big");
      row.append(coverFor(l.track_metadata), textBlock(l.track_metadata));
      box.append(row);
    }

    async function loadNow() {
      try {
        renderNow((await api(u + "/playing-now")).payload.listens);
      } catch (e) { if (!$("now").childElementCount) $("now").append(el("div", "empty", "再生状況を取得できませんでした。")); }
    }

    async function loadFirst(initial) {
      if (initial) { $("list").replaceChildren(skeleton(6)); $("more").hidden = true; }
      try {
        const [p, c] = await Promise.all([api(u + "/listens?count=" + PAGE), api(u + "/listen-count")]);
        $("count").textContent = c.payload.count.toLocaleString("ja-JP");
        const head = p.payload.listens;
        if (initial) { items = head; exhausted = head.length < PAGE; }
        else if (head.length) {
          // replace the newest page in place (picks up late MusicBrainz matches), keep older pages
          const oldest = head[head.length - 1].listened_at;
          items = head.concat(items.filter((x) => x.listened_at < oldest));
        }
        renderList();
      } catch (e) {
        if (e.notFound) { problem("ユーザーが見つかりません", "「" + name + "」という名前のユーザーは登録されていません。"); return; }
        if (initial) { $("list").replaceChildren(errorBox("履歴を読み込めませんでした。", () => loadFirst(true))); }
      }
    }

    async function loadMore() {
      const b = $("more-btn");
      if (!items.length) return;
      b.disabled = true;
      try {
        const p = await api(u + "/listens?count=" + PAGE + "&max_ts=" + items[items.length - 1].listened_at);
        items = items.concat(p.payload.listens);
        exhausted = p.payload.listens.length < PAGE;
        renderList();
      } catch (e) {
        $("list").append(errorBox("続きを読み込めませんでした。", loadMore));
      } finally { b.disabled = false; }
    }
    $("more-btn").addEventListener("click", loadMore);

    function tick() { loadNow(); loadFirst(false); }
    function start() { clearInterval(timer); timer = setInterval(tick, POLL_MS); }
    document.addEventListener("visibilitychange", () => {
      if (document.hidden) clearInterval(timer);
      else { tick(); start(); }
    });

    loadNow();
    loadFirst(true);
    start();
  }

  // ---- account ----
  let me = null; // { name, token, server_url } when signed in

  async function loadMe() {
    try {
      const r = await fetch("/api/me", { headers: { Accept: "application/json" } });
      me = r.ok ? await r.json() : null;
    } catch (e) { me = null; }
    const nav = $("acct");
    nav.replaceChildren();
    const a = el("a", null, me ? me.name : "ログイン");
    a.href = me ? "/settings" : "/auth/login";
    nav.append(a);
  }

  const LOGIN_ERRORS = {
    denied: "ログインがキャンセルされました。",
    failed: "ログインに失敗しました。もう一度お試しください。",
    closed: "このサーバは招待制です。登録済みのアカウントのみログインできます。",
    taken: "同じ名前のユーザーがすでに登録されています。",
    full: "現在、新規登録の受け付け上限に達しています。",
    disabled: "ログインはまだ設定されていません。",
  };

  function say(text, ok) {
    const m = $("set-msg");
    m.textContent = text;
    m.className = ok ? "msg ok" : "msg";
    m.hidden = false;
  }

  function settings() {
    document.title = "設定 - kiiteru";
    show("settings");
    const e = new URLSearchParams(location.search).get("e");
    if (e) { say(LOGIN_ERRORS[e] || LOGIN_ERRORS.failed); history.replaceState(null, "", "/settings"); }

    $("set-out").hidden = !!me;
    $("set-in").hidden = !me;
    if (!me) return;

    const tok = $("set-token");
    const fill = () => {
      tok.value = me.token;
      $("set-url").textContent = me.server_url + "/1/";
      $("set-profile").textContent = me.name;
      $("set-profile").href = "/u/" + encodeURIComponent(me.name);
    };
    fill();

    $("tok-show").addEventListener("click", (ev) => {
      const showing = tok.type === "text";
      tok.type = showing ? "password" : "text";
      ev.currentTarget.textContent = showing ? "表示" : "隠す";
      ev.currentTarget.setAttribute("aria-pressed", String(!showing));
    });

    $("tok-copy").addEventListener("click", async () => {
      try { await navigator.clipboard.writeText(me.token); say("トークンをコピーしました。", true); }
      catch (err) { tok.type = "text"; tok.select(); say("自動でコピーできませんでした。選択した文字列をコピーしてください。"); }
    });

    // two-step confirmation, inline (no modal)
    const regen = $("tok-regen");
    let armed = 0;
    regen.addEventListener("click", async () => {
      if (!armed) {
        regen.textContent = "本当に再発行する";
        regen.classList.add("btn-warn");
        $("regen-hint").hidden = false;
        armed = setTimeout(() => { armed = 0; regen.textContent = "トークンを再発行"; regen.classList.remove("btn-warn"); $("regen-hint").hidden = true; }, 6000);
        return;
      }
      clearTimeout(armed); armed = 0;
      regen.disabled = true;
      try {
        const r = await fetch("/api/me/token", { method: "POST" });
        if (!r.ok) throw new Error("HTTP " + r.status);
        me = await r.json();
        fill();
        say("トークンを再発行しました。クライアント側の設定を更新してください。", true);
      } catch (err) { say("再発行に失敗しました。もう一度お試しください。"); }
      finally { regen.disabled = false; regen.textContent = "トークンを再発行"; regen.classList.remove("btn-warn"); $("regen-hint").hidden = true; }
    });

    // ---- ListenBrainz export import ----
    const impGo = $("imp-go"), impStatus = $("imp-status"), impFile = $("imp-file");
    const note = (t, cls) => { impStatus.textContent = t; impStatus.className = "hint" + (cls ? " " + cls : ""); };
    const nf = (n) => Number(n).toLocaleString("ja-JP");
    let polling = 0;

    function renderImport(s) {
      if (s.state === "running") {
        impGo.disabled = true;
        note("取り込み中です。" + nf(s.read) + "件を読み込み、" + nf(s.added) + "件を追加しました。このページを閉じても続きます。");
        return false;
      }
      impGo.disabled = false;
      if (s.state === "done") {
        note("取り込みが完了しました。" + nf(s.added) + "件を追加し、" + nf(s.skipped) + "件は重複または不正のためスキップしました。", "ok");
      } else if (s.state === "error") {
        note("取り込みに失敗しました: " + s.error + "(" + nf(s.added) + "件は追加済みです)。", "bad");
      }
      return true;
    }
    function pollImport() {
      clearTimeout(polling);
      polling = setTimeout(async () => {
        try {
          const r = await fetch("/api/import");
          if (!r.ok) throw new Error("HTTP " + r.status);
          if (!renderImport(await r.json())) pollImport();
        } catch (err) { note("進捗を取得できませんでした。しばらくしてから、このページを開き直してください。", "bad"); impGo.disabled = false; }
      }, 1500);
    }
    // pick up a job that is already running (e.g. after a reload)
    fetch("/api/import").then((r) => r.ok ? r.json() : null).then((s) => { if (s && s.state === "running") { renderImport(s); pollImport(); } }).catch(() => {});

    impGo.addEventListener("click", async () => {
      const f = impFile.files[0];
      if (!f) { note("ファイルを選んでください。", "bad"); return; }
      impGo.disabled = true;
      note("アップロード中です(" + (f.size / 1048576).toFixed(1) + " MB)。完了するまでこのページを閉じないでください。");
      try {
        const r = await fetch("/api/import", { method: "POST", body: f });
        if (r.status === 202) { renderImport(await r.json()); pollImport(); return; }
        let msg = "HTTP " + r.status;
        try { msg = (await r.json()).error || msg; } catch (err) { /* keep status */ }
        note("取り込みを開始できませんでした: " + msg, "bad");
      } catch (err) { note("アップロードに失敗しました。通信状況を確認して、もう一度お試しください。", "bad"); }
      impGo.disabled = false;
    });

    $("logout").addEventListener("click", async () => {
      try { await fetch("/auth/logout", { method: "POST" }); } catch (err) { /* ignore */ }
      location.href = "/";
    });
  }

  // ---- routing ----
  const m = location.pathname.match(/^\/u\/([^/]+)\/?$/);
  loadMe().then(() => { if (location.pathname === "/settings") settings(); });
  if (location.pathname === "/settings") {
    show("settings");
  } else if (location.pathname === "/about") {
    show("about");
  } else if (m) {
    let name;
    try { name = decodeURIComponent(m[1]); } catch (e) { name = ""; }
    if (name) profile(name); else problem("ページが見つかりません", "URLを確認してください。");
  } else if (location.pathname === "/") {
    show("home");
    $("finder").addEventListener("submit", (ev) => {
      ev.preventDefault();
      const v = $("who").value.trim();
      if (v) location.href = "/u/" + encodeURIComponent(v);
    });
  } else {
    problem("ページが見つかりません", "URLを確認してください。");
  }
})();
