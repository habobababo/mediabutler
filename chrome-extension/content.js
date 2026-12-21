// Markiert Film-/Serientitel auf Webseiten: ✓ vorhanden, ↑ vorhanden in schlechterer Qualität,
// ◐ Serie da, Folge/Staffel fehlt, ✗ fehlt. Der Abgleich läuft über den MediaButler-Server.
(() => {
  const SKIP = new Set(["SCRIPT", "STYLE", "NOSCRIPT", "TEXTAREA", "INPUT", "SELECT", "OPTION", "CODE", "PRE", "SVG", "TITLE", "HEAD"]);
  // stark: Release-Name oder Folge, schwach: „Titel (2024)“ – schwache Treffer nur zeigen, wenn vorhanden
  const RE_EP = /\bS\d{1,2}E\d{1,3}\b|\b\d{1,2}x\d{2,3}\b/i;
  const RE_SEASON = /(?:^|[\s._\-[(])(?:S\d{1,2}|Staffel[\s._]*\d{1,2}|Season[\s._]*\d{1,2})(?:$|[\s._\-\])])/i;
  const RE_QUAL = /(?:^|[^a-z0-9])(?:\d{3,4}p|4k|uhd|blu-?ray|bdrip|web-?dl|web-?rip|hdtv|dvdrip|remux|x26[45]|h26[45]|hevc|xvid)(?:[^a-z0-9]|$)/i;
  const RE_QUALG = new RegExp(RE_QUAL.source, "gi");
  const RE_DOTYEAR = /[A-Za-zäöüÄÖÜ]{2,}[._](?:19|20)\d\d(?:[._]|$)/;
  const RE_PARYEAR = /^[^()]{2,80}\((?:19|20)\d\d\)/;
  const LOOK = {
    have: ["✓", "#2f9e57", "In der Mediathek"],
    better: ["↑", "#d4a017", "Vorhanden, aber in schlechterer Qualität"],
    part: ["◐", "#d4a017", "Serie vorhanden, aber nicht komplett"],
    missing: ["✗", "#8a8f98", "Nicht in der Mediathek"],
  };

  let opts = { mark: true, markMissing: true, markOff: [] };
  let seen = new WeakSet();
  const results = new Map(); // Titel -> Ergebnis
  let timer = null;

  function strength(t) {
    if (t.length < 4 || t.length > 200 || t.split(/\s+/).length > 20) return 0;
    if (RE_EP.test(t)) return 2;
    const quals = (t.match(RE_QUALG) || []).length;
    // Release-Name: keine Leerzeichen, Punkte/Unterstriche, beginnt mit Buchstaben, hat Jahr oder Qualität
    if (!/\s/.test(t) && /[._]/.test(t) && /^[A-Za-zÄÖÜäöü0-9]/.test(t) && (RE_DOTYEAR.test(t) || quals)) return 2;
    if (quals >= 2 || RE_SEASON.test(t) && quals) return 2;
    if (RE_PARYEAR.test(t) || RE_SEASON.test(t)) return 1;
    return 0;
  }

  function active() {
    return opts.mark && !opts.markOff.includes(location.hostname);
  }

  function collect() {
    const found = new Map(); // Titel -> [{node, strong}]
    const walker = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT, {
      acceptNode(n) {
        const p = n.parentElement;
        if (!p || SKIP.has(p.tagName) || p.closest(".mb-badge,[contenteditable=true]")) return NodeFilter.FILTER_REJECT;
        return NodeFilter.FILTER_ACCEPT;
      },
    });
    for (let n = walker.nextNode(); n; n = walker.nextNode()) {
      if (seen.has(n)) continue;
      const t = n.nodeValue.trim();
      const s = strength(t);
      if (!s) continue;
      seen.add(n);
      if (!found.has(t)) found.set(t, []);
      found.get(t).push({ node: n, strong: s === 2 });
    }
    return found;
  }

  function badge(node, r, strong) {
    if (!r || !LOOK[r.st]) return;
    if (r.st === "missing" && (!strong || !opts.markMissing)) return;
    const [sym, color, label] = LOOK[r.st];
    const b = document.createElement("span");
    b.className = "mb-badge";
    b.textContent = sym;
    b.title = "MediaButler: " + (r.info || label);
    b.style.cssText = `all:initial;display:inline-block;margin:0 0 0 4px;padding:0 4px;border-radius:4px;background:${color};` +
      "color:#fff;font:bold 11px/15px system-ui,sans-serif;vertical-align:middle;cursor:help;";
    node.parentNode && node.parentNode.insertBefore(b, node.nextSibling);
  }

  async function scan() {
    if (!active() || !document.body) return;
    const found = collect();
    const ask = [...found.keys()].filter(t => !results.has(t));
    for (let i = 0; i < ask.length; i += 200) {
      const chunk = ask.slice(i, i + 200);
      let res;
      try { res = await chrome.runtime.sendMessage({ type: "check", titles: chunk }); } catch { return; }
      if (!res || !res.items) return;
      res.items.forEach((r, j) => results.set(chunk[j], r));
    }
    for (const [t, list] of found) for (const x of list) badge(x.node, results.get(t), x.strong);
  }

  function clear() {
    document.querySelectorAll(".mb-badge").forEach(b => b.remove());
    seen = new WeakSet();
  }

  function later() {
    clearTimeout(timer);
    timer = setTimeout(scan, 800);
  }

  chrome.storage.sync.get({ mark: true, markMissing: true, markOff: [] }).then(o => {
    opts = o;
    scan();
    new MutationObserver(ms => {
      if (ms.some(m => [...m.addedNodes].some(n => !(n.classList && n.classList.contains("mb-badge"))))) later();
    }).observe(document.body, { childList: true, subtree: true });
  });

  chrome.storage.onChanged.addListener(ch => {
    let changed = false;
    for (const k of ["mark", "markMissing", "markOff"]) if (ch[k]) { opts[k] = ch[k].newValue; changed = true; }
    if (ch.server || ch.apiKey || ch.user || ch.pass) { results.clear(); changed = true; }
    if (changed) { clear(); scan(); }
  });
})();
