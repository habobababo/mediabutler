const $ = (i) => document.getElementById(i);
chrome.storage.sync.get({ server: "", apiKey: "", user: "", pass: "" }).then((c) => { for (const k in c) $(k).value = c[k]; });
$("save").onclick = async () => {
  await chrome.storage.sync.set({ server: $("server").value.trim(), apiKey: $("apiKey").value.trim(), user: $("user").value.trim(), pass: $("pass").value });
  $("m").textContent = "Gespeichert. Click'n'Load wird jetzt umgeleitet.";
};
$("send").onclick = () => {
  const links = ($("links").value.match(/https?:\/\/[^\s"'<>]+/g) || []);
  chrome.runtime.sendMessage({ type: "send", links }, () => { $("links").value = ""; $("m").textContent = "Gesendet."; });
};

$("ck").onclick = () => chrome.runtime.sendMessage({ type: "sendCookies" });

// Titel-Markierung: an/aus, fehlende zeigen, je Seite abschalten
let host = "";
async function drawSite() {
  const { markOff } = await chrome.storage.sync.get({ markOff: [] });
  $("site").style.display = host ? "" : "none";
  $("site").textContent = markOff.includes(host) ? "Auf " + host + " wieder markieren" : "Auf " + host + " nicht markieren";
}
chrome.storage.sync.get({ mark: true, markMissing: true }).then(o => { $("mark").checked = o.mark; $("markMissing").checked = o.markMissing; });
$("mark").onchange = () => chrome.storage.sync.set({ mark: $("mark").checked });
$("markMissing").onchange = () => chrome.storage.sync.set({ markMissing: $("markMissing").checked });
chrome.tabs.query({ active: true, currentWindow: true }).then(([t]) => {
  try { const u = new URL(t.url); if (/^https?:$/.test(u.protocol)) host = u.hostname; } catch {}
  drawSite();
});
$("site").onclick = async () => {
  const { markOff } = await chrome.storage.sync.get({ markOff: [] });
  const next = markOff.includes(host) ? markOff.filter(h => h !== host) : [...markOff, host];
  await chrome.storage.sync.set({ markOff: next });
  drawSite();
};
