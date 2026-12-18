// Dashboard helpers: theme toggle + copy-to-clipboard buttons.
(function () {
  "use strict";

  // A "Play" button becomes the stream's audio player; any other player on the
  // page is paused, so two streams of a call do not talk over each other
  // unless started on purpose.
  document.addEventListener("click", function (ev) {
    var play = ev.target.closest("[data-play-audio]");
    if (!play) return;
    document.querySelectorAll("audio").forEach(function (a) { a.pause(); });
    var audio = document.createElement("audio");
    audio.controls = true;
    audio.autoplay = true;
    audio.className = "row-audio";
    audio.src = play.dataset.playAudio;
    audio.addEventListener("error", function () {
      var note = document.createElement("span");
      note.className = "muted";
      note.textContent = "No audio";
      audio.replaceWith(note);
    });
    play.replaceWith(audio);
  });

  // "Send to support" selection: the calls and streams ticked in the lists,
  // kept in sessionStorage so it survives the lists' auto-refresh, paging and
  // moving between the SIP calls and Streams pages. The bar at the bottom
  // opens the admin panel's form with them (?call=…&stream=…).
  var SEL_KEY = "vq-support-selection";
  var SEL_MAX = 100;
  function selLoad() {
    try {
      var v = JSON.parse(sessionStorage.getItem(SEL_KEY) || "{}");
      return { call: v.call || [], stream: v.stream || [] };
    } catch (e) {
      return { call: [], stream: [] };
    }
  }
  function selSave(sel) { sessionStorage.setItem(SEL_KEY, JSON.stringify(sel)); }
  function selSet(sel, kind, id, on) {
    var list = sel[kind];
    var i = list.indexOf(id);
    if (on && i < 0 && sel.call.length + sel.stream.length < SEL_MAX) list.push(id);
    if (!on && i >= 0) list.splice(i, 1);
  }
  function selSync() {
    var sel = selLoad();
    document.querySelectorAll("input[data-sel]").forEach(function (box) {
      box.checked = sel[box.dataset.sel].indexOf(box.dataset.selId) >= 0;
    });
    document.querySelectorAll("input[data-sel-all]").forEach(function (all) {
      var boxes = all.closest("table").querySelectorAll("input[data-sel]");
      var on = boxes.length > 0;
      boxes.forEach(function (b) { on = on && b.checked; });
      all.checked = on;
    });
    var n = sel.call.length + sel.stream.length;
    var q = sel.call.map(function (id) { return "call=" + encodeURIComponent(id); })
      .concat(sel.stream.map(function (id) { return "stream=" + encodeURIComponent(id); }));
    // every "Send … to support" button of the selection: the bar and the lists' page heads
    document.querySelectorAll("[data-sel-send]").forEach(function (a) {
      a.href = a.getAttribute("href").split("?")[0] + (q.length ? "?" + q.join("&") : "");
      if (a.dataset.titleEmpty === undefined) return;
      a.setAttribute("aria-disabled", n === 0 ? "true" : "false");
      a.title = n === 0 ? a.dataset.titleEmpty : "Send the ticked calls and streams to Sevana's support";
      var cnt = a.querySelector("[data-sel-n]");
      if (cnt) cnt.textContent = n ? " (" + n + ")" : "";
    });
    var bar = document.getElementById("sel-bar");
    if (!bar) return;
    // not over the form the bar leads to
    bar.hidden = n === 0 || document.getElementById("support-form") !== null;
    var parts = [];
    if (sel.call.length) parts.push(sel.call.length + (sel.call.length === 1 ? " call" : " calls"));
    if (sel.stream.length) parts.push(sel.stream.length + (sel.stream.length === 1 ? " stream" : " streams"));
    bar.querySelector("[data-sel-count]").textContent = parts.join(", ") + " selected" + (n >= SEL_MAX ? " (the most one bundle takes)" : "");
  }
  // a disabled link button (nothing ticked yet) goes nowhere
  document.addEventListener("click", function (ev) {
    var a = ev.target.closest && ev.target.closest("a[aria-disabled=true]");
    if (a) ev.preventDefault();
  });
  document.addEventListener("change", function (ev) {
    var box = ev.target;
    if (!box.matches || !box.matches("input[data-sel], input[data-sel-all]")) return;
    var sel = selLoad();
    if (box.dataset.selAll !== undefined) {
      box.closest("table").querySelectorAll("input[data-sel]").forEach(function (b) {
        selSet(sel, b.dataset.sel, b.dataset.selId, box.checked);
      });
    } else {
      selSet(sel, box.dataset.sel, box.dataset.selId, box.checked);
    }
    selSave(sel);
    selSync();
  });
  document.addEventListener("click", function (ev) {
    if (ev.target.closest("[data-history-back]")) {
      history.back();
      return;
    }
    if (!ev.target.closest("[data-sel-clear]")) return;
    selSave({ call: [], stream: [] });
    selSync();
    // on the form itself: show it with nothing selected
    if (ev.target.closest("#support-form")) location.href = location.pathname;
  });
  // Sending clears the selection: the next report starts afresh.
  document.addEventListener("submit", function (ev) {
    if (ev.target.id === "support-form" && !(ev.submitter && ev.submitter.hasAttribute("formaction"))) {
      selSave({ call: [], stream: [] });
    }
  });
  document.addEventListener("DOMContentLoaded", selSync);
  document.addEventListener("htmx:afterSwap", selSync);

  document.addEventListener("click", function (ev) {
    var btn = ev.target.closest("#theme-toggle, [data-copy], [data-copy-text], [data-copy-perma]");
    if (!btn) return;

    if (btn.id === "theme-toggle") {
      var root = document.documentElement;
      var dark = root.dataset.theme === "dark";
      if (dark) {
        delete root.dataset.theme;
      } else {
        root.dataset.theme = "dark";
      }
      localStorage.setItem("vq-theme", dark ? "light" : "dark");
      return;
    }

    // data-copy-perma copies the page URL; data-copy-text a literal value;
    // data-copy="#selector" the target element's text.
    var text;
    if (btn.dataset.copyPerma !== undefined) {
      text = location.href;
    } else {
      text = btn.dataset.copyText;
    }
    if (!text && btn.dataset.copy) {
      var el = document.querySelector(btn.dataset.copy);
      text = el ? el.textContent : "";
    }
    if (!text) return;
    navigator.clipboard.writeText(text).then(function () {
      var old = btn.textContent;
      btn.textContent = "Copied";
      setTimeout(function () { btn.textContent = old; }, 1200);
    });
  });
})();
