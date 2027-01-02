// Light or dark theme: the system's unless the user picked one with the
// moon button (remembered in this browser; theme.js sets it at the start).
document.addEventListener("click", function (e) {
  if (!e.target.closest("[data-theme-toggle]")) return;
  var root = document.documentElement;
  var cur = root.getAttribute("data-theme") ||
    (window.matchMedia && window.matchMedia("(prefers-color-scheme: dark)").matches ? "dark" : "light");
  var next = cur === "dark" ? "light" : "dark";
  root.setAttribute("data-theme", next);
  var m = document.querySelector('meta[name="color-scheme"]');
  if (m) m.setAttribute("content", next);
  try { localStorage.setItem("bz-theme", next); } catch (e) { /* private mode */ }
});

// onContent runs f when the page is there, and again each time the refresh
// below has put new content in its place.
var contentSetup = [];
function onContent(f) {
  contentSetup.push(f);
  document.addEventListener("DOMContentLoaded", f);
}

// Confirmation for destructive actions: <form data-confirm="Really?">
document.addEventListener("submit", function (e) {
  var msg = e.target.getAttribute("data-confirm");
  if (msg && !window.confirm(msg)) e.preventDefault();
});

// Show only the fields of the selected storage type. data-kind lists the
// types a field belongs to, separated by spaces.
function syncKind() {
  var sel = document.getElementById("kind");
  if (!sel) return;
  document.querySelectorAll("[data-kind]").forEach(function (el) {
    el.hidden = el.getAttribute("data-kind").split(" ").indexOf(sel.value) < 0;
    el.querySelectorAll("input,textarea,select").forEach(function (i) { i.disabled = el.hidden; });
  });
}
document.addEventListener("change", function (e) {
  if (e.target.id === "kind") syncKind();
});
onContent(syncKind);

// Selects and check boxes that apply at once (the language switch, the
// Recent activity filter).
document.addEventListener("change", function (e) {
  if (e.target.matches && e.target.matches("select[data-autosubmit], input[data-autosubmit]")) e.target.form.submit();
});

// Copy buttons: <button data-copy="#id">
document.addEventListener("click", function (e) {
  var sel = e.target.getAttribute && e.target.getAttribute("data-copy");
  if (!sel) return;
  var el = document.querySelector(sel);
  if (el && navigator.clipboard) {
    navigator.clipboard.writeText(el.textContent.trim());
    e.target.textContent = "Copied";
  }
});

// Pages with active runs refresh themselves: every 5 seconds (or the number in
// data-autorefresh) the page is read again and its content is exchanged. Not
// the whole page: it would flash and lose the place (#216). The request marks
// itself with a short cookie: it is not the user's activity, so it does not
// keep the session alive past the idle timeout (0.78 F1). The console clears
// the cookie.
(function () {
  var timer = 0, sending = false;
  function unmark() { document.cookie = "bz_autorefresh=; path=/; max-age=0; SameSite=Strict"; }
  // The user is doing something in the content: the next time then.
  function busy(main) {
    var a = document.activeElement;
    if (a && main.contains(a) && /^(INPUT|SELECT|TEXTAREA)$/.test(a.tagName)) return true;
    if (main.querySelector("details.row-menu[open], dialog[open]")) return true;
    var s = window.getSelection && window.getSelection();
    return !!s && !s.isCollapsed && main.contains(s.anchorNode);
  }
  function plan() {
    clearTimeout(timer);
    var el = document.querySelector("[data-autorefresh]");
    if (el) timer = setTimeout(refresh, (Number(el.getAttribute("data-autorefresh")) || 5) * 1000);
  }
  function script(d) {
    var s = d.querySelector('script[src^="/static/app.js"]');
    return s && s.getAttribute("src");
  }
  function reload() {
    document.cookie = "bz_autorefresh=1; path=/; max-age=30; SameSite=Strict";
    location.reload();
  }
  function exchange(doc) {
    var main = document.querySelector("main"), fresh = doc.querySelector("main");
    // Another version of the console, or a page of another kind.
    if (!main || !fresh || script(doc) !== script(document) || doc.body.className !== document.body.className) { reload(); return; }
    var open = [], wide = [];
    main.querySelectorAll("details:not(.row-menu)").forEach(function (d) { open.push(d.open); });
    main.querySelectorAll(".table-wrap, pre").forEach(function (t) { wide.push([t.scrollLeft, t.scrollTop, t.scrollTop + t.clientHeight >= t.scrollHeight - 4]); });
    var typed = {};
    main.querySelectorAll("[data-filter-table] [data-filter-text]").forEach(function (i, n) { typed[n] = i.value; });
    main.replaceChildren.apply(main, Array.prototype.slice.call(document.adoptNode(fresh).childNodes));
    var all = main.querySelectorAll("details:not(.row-menu)");
    if (all.length === open.length) all.forEach(function (d, i) { d.open = open[i]; });
    var nav = document.querySelector("#side nav"), freshNav = doc.querySelector("#side nav");
    if (nav && freshNav && nav.innerHTML !== freshNav.innerHTML) nav.replaceWith(document.adoptNode(freshNav));
    if (document.title !== doc.title) document.title = doc.title;
    contentSetup.forEach(function (f) { f(); });
    main.querySelectorAll("[data-filter-table] [data-filter-text]").forEach(function (i, n) {
      if (typed[n]) { i.value = typed[n]; i.dispatchEvent(new Event("input", { bubbles: true })); }
    });
    main.querySelectorAll(".table-wrap, pre").forEach(function (t, i) {
      if (!wide[i]) return;
      t.scrollLeft = wide[i][0];
      t.scrollTop = wide[i][2] && t.tagName === "PRE" && wide[i][1] > 0 ? t.scrollHeight : wide[i][1];
    });
  }
  function refresh() {
    var main = document.querySelector("main");
    if (sending || !main) return;
    if (document.hidden || busy(main)) { plan(); return; }
    if (!window.fetch || !window.DOMParser || !main.replaceChildren) { reload(); return; }
    document.cookie = "bz_autorefresh=1; path=/; max-age=30; SameSite=Strict";
    fetch(location.href, { credentials: "same-origin", cache: "no-store" }).then(function (r) {
      if (r.redirected || !r.ok) { reload(); return null; } // the sign-in, or an error page
      return r.text();
    }).then(function (html) {
      unmark();
      if (html === null || sending) return;
      // Meanwhile the user may have opened a menu or started to type.
      if (!busy(main)) exchange(new DOMParser().parseFromString(html, "text/html"));
      plan();
    }).catch(function () { unmark(); plan(); }); // the console restarts: try again
  }
  document.addEventListener("DOMContentLoaded", function () {
    unmark();
    plan();
    // A refresh must not interrupt a form being sent (e.g. after a confirm).
    document.addEventListener("submit", function (e) {
      if (!e.defaultPrevented) { sending = true; clearTimeout(timer); }
    });
  });
})();

// Sidebar clock: the console server's time, ticking every second. It counts
// from the server time at page load, so a wrong PC clock does not matter.
document.addEventListener("DOMContentLoaded", function () {
  var el = document.getElementById("sideclock");
  if (!el) return;
  var delta = Number(el.getAttribute("data-ms")) - Date.now();
  var off = Number(el.getAttribute("data-off")) * 1000;
  // data-fmt: the date format of the console language (datetime.go).
  var fmt = el.getAttribute("data-fmt") || "YYYY-MM-DD hh:mm:ss";
  var pad = function (n) { return (n < 10 ? "0" : "") + n; };
  var tick = function () {
    var d = new Date(Date.now() + delta + off); // read in UTC = server zone
    var v = {
      YYYY: d.getUTCFullYear(), MM: pad(d.getUTCMonth() + 1), DD: pad(d.getUTCDate()),
      M: d.getUTCMonth() + 1, D: d.getUTCDate(),
      hh: pad(d.getUTCHours()), mm: pad(d.getUTCMinutes()), ss: pad(d.getUTCSeconds())
    };
    el.textContent = fmt.replace(/YYYY|MM|DD|hh|mm|ss|M|D/g, function (t) { return v[t]; });
  };
  setInterval(tick, 1000);
});

// Schedule form: show the fields of the selected schedule type.
// Elements list the types they belong to in data-sched="daily interval".
function syncSched() {
  var sel = document.getElementById("sched_kind");
  if (!sel) return;
  document.querySelectorAll("[data-sched]").forEach(function (el) {
    var on = el.getAttribute("data-sched").split(" ").indexOf(sel.value) >= 0;
    el.hidden = !on;
    el.querySelectorAll("input,select").forEach(function (i) { i.disabled = !on; });
  });
}
document.addEventListener("change", function (e) {
  if (e.target.id === "sched_kind") syncSched();
});
onContent(syncSched);

// ---- disk image jobs

function inventory() {
  var el = document.getElementById("inventory");
  if (!el) return {};
  try { return JSON.parse(el.textContent) || {}; } catch (e) { return {}; }
}

function fmtBytes(b) {
  var u = ["B", "KiB", "MiB", "GiB", "TiB"], i = 0;
  while (b >= 1024 && i < u.length - 1) { b /= 1024; i++; }
  return (i ? b.toFixed(1) : b) + " " + u[i];
}

var partKinds = {
  "C12A7328-F81F-11D2-BA4B-00A0C93EC93B": "EFI System",
  "E3C9E316-0B5C-4DB8-817D-F92DF00215AE": "Microsoft Reserved",
  "EBD0A0A2-B9E5-4433-87C0-68B6B72699C7": "Basic data",
  "DE94BBA4-06D1-4D40-A16A-BFD50179D6AC": "Recovery"
};

function partText(p) {
  var parts = [p.number + ".", fmtBytes(p.length)];
  if (p.mount_points) parts.push(p.mount_points.map(function (m) { return m.replace(/\\+$/, ""); }).join(" "));
  if (p.label) parts.push("“" + p.label + "”");
  if (p.file_system) parts.push(p.file_system);
  var kind = partKinds[(p.gpt_type || "").toUpperCase()];
  if (kind) parts.push("(" + kind + ")");
  return parts.join("  ");
}

function el(tag, attrs, text) {
  var e = document.createElement(tag);
  for (var k in attrs || {}) e.setAttribute(k, attrs[k]);
  if (text) e.textContent = text;
  return e;
}

function syncJobKind() {
  var sel = document.querySelector("input[name=kind]:checked");
  if (!sel) return;
  document.querySelectorAll("[data-jobkind]").forEach(function (box) {
    var on = box.getAttribute("data-jobkind") === sel.value;
    box.hidden = !on;
    box.querySelectorAll("input,textarea,select").forEach(function (i) { i.disabled = !on; });
  });
  // Checkpoint and excluded-disk options are for Hyper-V only: not for a
  // Proxmox node or a VMware host.
  var agentSel = document.getElementById("agent_sel");
  var agentOpt = agentSel && agentSel.options[agentSel.selectedIndex];
  var notHV = !!agentOpt && (agentOpt.hasAttribute("data-pvehost") || agentOpt.value.indexOf("vmware:") === 0);
  document.querySelectorAll("[data-hvonly]").forEach(function (box) {
    if (!notHV) return;
    box.hidden = true;
    box.querySelectorAll("input,textarea,select").forEach(function (i) { i.disabled = true; });
  });
  // The quiescing option is for VMware hosts only.
  var isVMw = !!agentOpt && agentOpt.value.indexOf("vmware:") === 0;
  document.querySelectorAll("[data-vmwonly]").forEach(function (box) {
    if (isVMw) return;
    box.hidden = true;
    box.querySelectorAll("input,textarea,select").forEach(function (i) { i.disabled = true; });
  });
  // The VSS choice is for file backups of Windows agents, and of jobs for
  // several agents that may include Windows ones (#90).
  var isWin = !!agentOpt && (agentOpt.hasAttribute("data-windows") || ["group:all", "group:windows", "group:agents"].indexOf(agentOpt.value) >= 0);
  document.querySelectorAll("[data-winonly]").forEach(function (box) {
    if (isWin) return;
    box.hidden = true;
    box.querySelectorAll("input,textarea,select").forEach(function (i) { i.disabled = true; });
  });
  // Boot test checks are for Proxmox nodes only.
  var isPVE = !!agentOpt && agentOpt.hasAttribute("data-pvehost");
  document.querySelectorAll("[data-pveonly]").forEach(function (box) {
    if (isPVE) return;
    box.hidden = true;
    box.querySelectorAll("input,textarea,select").forEach(function (i) { i.disabled = true; });
  });
  document.querySelectorAll("[data-notkind]").forEach(function (el) {
    var off = el.getAttribute("data-notkind") === sel.value;
    el.hidden = off;
    el.querySelectorAll("select,input").forEach(function (i) { i.disabled = off; });
  });
  document.querySelectorAll("[data-jobkind-opt]").forEach(function (o) {
    o.hidden = o.disabled = o.getAttribute("data-jobkind-opt") !== sel.value;
    if (o.disabled && o.selected) { o.parentNode.value = "daily"; syncSched(); }
  });
  var after = document.querySelector("option[value=after]");
  if (sel.value === "copy" && after && !after.dataset.touched) { after.dataset.touched = "1"; after.parentNode.value = "after"; syncSched(); }
  if (sel.value === "image") syncDiskChoice();
}

function renderDiskPicker() {
  var box = document.getElementById("disk-picker");
  var agentSel = document.getElementById("agent_sel");
  if (!box || !agentSel) return;
  box.textContent = "";
  var opt = agentSel.options[agentSel.selectedIndex];
  if (opt && /^\d+$/.test(opt.value) && !opt.hasAttribute("data-windows")) { // #217
    var linux = opt.hasAttribute("data-linux");
    box.appendChild(el("p", {}, box.getAttribute("data-not-windows") + (linux ? " " + box.getAttribute("data-use-system") : "")));
    if (linux) {
      var use = el("button", { type: "button", "class": "secondary" }, box.getAttribute("data-system-button"));
      use.addEventListener("click", function () {
        var r = document.querySelector("input[name=kind][value=system]");
        if (r) { r.checked = true; r.dispatchEvent(new Event("change", { bubbles: true })); r.focus(); }
      });
      box.appendChild(use);
    }
    return;
  }
  var disks = inventory()[agentSel.value];
  if (!disks || !disks.length) {
    box.appendChild(el("p", { "class": "muted" }, box.getAttribute("data-no-disks")));
    return;
  }
  var chosen = disks.filter(function (d) { return d.system; })[0] || disks[0];
  // "All disks": every internal disk in one job, also disks added later.
  {
    var all = el("div", { "class": "disk" });
    var allHead = el("label", { "class": "check" });
    allHead.appendChild(el("input", { type: "radio", name: "image_disk", value: "-1" }));
    allHead.appendChild(document.createTextNode(" " + (box.getAttribute("data-all") || "All disks")));
    all.appendChild(allHead);
    all.appendChild(el("p", { "class": "muted small" }, box.getAttribute("data-all-hint") || ""));
    // Disks All disks leaves out (#83), named by serial number, model and
    // size (or disk ID), not by number; at least one disk stays.
    var internal = disks.filter(function (d) { return d.style !== "raw" && (d.partitions || []).length && !d.bus; });
    if (internal.length > 1) {
      var ex = el("div", { "class": "parts" });
      ex.appendChild(el("p", { "class": "muted small" }, box.getAttribute("data-exclude") || ""));
      internal.forEach(function (d) {
        var key = diskKey(d);
        var l = el("label", { "class": "check" });
        var cb = el("input", { type: "checkbox", name: "image_exclude", value: key ? JSON.stringify(key) : "", "data-disk": "-1" });
        if (!key) cb.setAttribute("data-unusable", "1");
        l.appendChild(cb);
        var serial = d.serial && d.serial.trim() ? ", " + (box.getAttribute("data-serial") || "serial number") + " " + d.serial.trim() : "";
        l.appendChild(document.createTextNode(" Disk " + d.number + " — " + (d.model || "disk") + ", " + fmtBytes(d.size) + serial + (key ? "" : " — " + (box.getAttribute("data-unusable") || ""))));
        ex.appendChild(l);
      });
      all.appendChild(ex);
    }
    box.appendChild(all);
  }
  disks.forEach(function (d) {
    var wrap = el("div", { "class": "disk" });
    var head = el("label", { "class": "check" });
    var radio = el("input", { type: "radio", name: "image_disk", value: d.number });
    if (d === chosen) radio.checked = true;
    head.appendChild(radio);
    head.appendChild(document.createTextNode(" Disk " + d.number + " — " + (d.model || "disk") + ", " + fmtBytes(d.size) + ", " + d.style.toUpperCase() + (d.system ? "  (system disk)" : "") + (d.bus ? "  (" + d.bus + ")" : "")));
    wrap.appendChild(head);
    var parts = el("div", { "class": "parts" });
    (d.partitions || []).forEach(function (p) {
      var l = el("label", { "class": "check" });
      var cb = el("input", { type: "checkbox", name: "image_parts", value: p.number, "data-disk": d.number });
      cb.checked = true;
      l.appendChild(cb);
      l.appendChild(document.createTextNode(" " + partText(p)));
      parts.appendChild(l);
    });
    wrap.appendChild(parts);
    box.appendChild(wrap);
  });
  syncDiskChoice();
}

// Only partitions of the selected disk are submitted, and the disks to
// leave out only with All disks.
function syncDiskChoice() {
  var r = document.querySelector("input[name=image_disk]:checked");
  document.querySelectorAll("input[name=image_parts],input[name=image_exclude]").forEach(function (cb) {
    var on = r && cb.getAttribute("data-disk") === r.value;
    cb.disabled = !on || cb.hasAttribute("data-unusable");
    cb.parentNode.classList.toggle("muted", !on);
  });
}

// diskKey names a disk to leave out of All disks as the console stores it
// (imaging.DiskKey): serial number, model and size, or without a serial
// number the GPT disk ID or MBR signature; null when it has neither.
function diskKey(d) {
  var k = { model: (d.model || "").trim(), serial: (d.serial || "").trim(), size: d.size };
  if (!k.serial) {
    if (d.style === "gpt" && d.gpt_disk_id) k.gpt_disk_id = d.gpt_disk_id.trim().toUpperCase();
    else if (d.style === "mbr" && d.mbr_signature) k.mbr_signature = d.mbr_signature;
    else return null;
  }
  return k;
}

function renderRestoreDisks() {
  var agentSel = document.getElementById("restore_agent");
  var diskSel = document.getElementById("restore_disk");
  if (!agentSel || !diskSel) return;
  diskSel.textContent = "";
  var disks = (inventory()[agentSel.value] || []).filter(function (d) { return !d.system; });
  if (!disks.length) {
    var o = el("option", { value: "" }, "No other disks reported by this agent");
    diskSel.appendChild(o);
    return;
  }
  disks.forEach(function (d) {
    var used = (d.partitions || []).length ? (d.partitions.length + " partitions") : "empty";
    diskSel.appendChild(el("option", { value: d.number }, "Disk " + d.number + " — " + (d.model || "disk") + ", " + fmtBytes(d.size) + ", " + used));
  });
}

// ---- Proxmox VM jobs

function renderVMPicker() {
  var box = document.getElementById("vm-picker");
  var agentSel = document.getElementById("agent_sel");
  var data = document.getElementById("pve-inventory");
  if (!box || !agentSel || !data) return;
  var inv = {};
  try { inv = JSON.parse(data.textContent) || {}; } catch (e) {}
  box.textContent = "";
  var guests = inv[agentSel.value];
  if (!guests) {
    box.appendChild(el("p", { "class": "muted" }, box.getAttribute("data-no-host")));
    return;
  }
  if (!guests.length) {
    box.appendChild(el("p", { "class": "muted" }, "No VMs or containers on this node yet."));
    return;
  }
  // Proxmox lists virtual machines (QEMU) and containers (LXC) apart.
  var vms = guests.filter(function (g) { return g.type !== "lxc"; });
  var cts = guests.filter(function (g) { return g.type === "lxc"; });
  [[vms, box.getAttribute("data-vms-label") || "Virtual machines (QEMU)"], [cts, box.getAttribute("data-cts-label") || "Containers (LXC)"]].forEach(function (grp) {
    if (!grp[0].length) return;
    if (cts.length) box.appendChild(el("p", { "class": "small muted" }, grp[1] + " · " + grp[0].length));
    grp[0].forEach(function (g) {
      var l = el("label", { "class": "check" });
      var cb = el("input", { type: "checkbox", name: "vms", value: g.vmid });
      l.appendChild(cb);
      var label = g.id ? (g.name || g.id) : g.vmid + "  " + (g.name || "");
      l.appendChild(document.createTextNode(" " + label + "  (" + fmtBytes(g.maxdisk || 0) + ", " + g.status + (agentSel.value.indexOf("hvcluster:") === 0 ? ", " + g.node : "") + ")"));
      box.appendChild(l);
    });
  });
}

// ---- Proxmox host configuration (files job on a Proxmox VE node)

function syncPVEHostHint() {
  var hint = document.getElementById("pvehost-hint");
  var agentSel = document.getElementById("agent_sel");
  if (!hint || !agentSel) return;
  var opt = agentSel.options[agentSel.selectedIndex];
  hint.hidden = !(opt && opt.hasAttribute("data-pvehost"));
}

// A job for several agents backs up files and folders, disk images or Linux
// systems: show the agent choice and leave out the other kinds.
function syncGroupChoice() {
  var sel = document.getElementById("agent_sel");
  if (!sel) return;
  var opt = sel.options[sel.selectedIndex];
  var group = !!(opt && opt.hasAttribute("data-group"));
  // A Hyper-V cluster is backed up with a virtual machines job only.
  var cluster = !!(opt && opt.hasAttribute("data-hvcluster"));
  var box = document.getElementById("group-agents"), hint = document.getElementById("group-hint");
  if (box) box.hidden = !(group && sel.value === "group:agents");
  if (hint) hint.hidden = !group;
  var chint = document.getElementById("hvcluster-hint");
  if (chint) chint.hidden = !cluster;
  var nhint = document.getElementById("hvnode-hint");
  if (nhint) nhint.hidden = !(opt && opt.hasAttribute("data-hvnode"));
  document.querySelectorAll("[data-hostonly]").forEach(function (n) { n.hidden = cluster; });
  document.querySelectorAll("[data-clusteronly]").forEach(function (n) { n.hidden = !cluster; });
  var note = document.getElementById("group-image-note");
  if (note) note.hidden = !group;
  document.querySelectorAll("[data-single-agent]").forEach(function (n) { n.hidden = group || cluster; });
  var form = sel.closest("form");
  if (!form) return;
  // An agent without root (user mode, #161) runs files, Microsoft 365 and
  // copy jobs only.
  var user = !!(opt && opt.hasAttribute("data-usermode"));
  var uhint = document.getElementById("usermode-hint");
  if (uhint) uhint.hidden = !user;
  var allowed = cluster ? ["vm"] : group ? ["files", "image", "system"] : user ? ["files", "m365", "copy"] : null;
  form.querySelectorAll("input[name=kind]").forEach(function (k) {
    var lbl = k.closest("label");
    if (lbl) lbl.hidden = !!allowed && allowed.indexOf(k.value) < 0;
  });
  var cur = form.querySelector("input[name=kind]:checked");
  if (allowed && cur && allowed.indexOf(cur.value) < 0) {
    form.querySelector("input[name=kind][value=" + allowed[0] + "]").checked = true;
    syncJobKind();
  }
}

// Edit page of a job for several agents: the checked agents are the ones
// backed up ("agents") or the ones left out (all of an operating system).
function syncGroupScope() {
  var sel = document.getElementById("group_scope");
  if (!sel) return;
  var chosen = sel.value === "agents";
  document.querySelectorAll("[data-groupbox]").forEach(function (b) { b.name = chosen ? "group_agents" : "group_exclude"; });
  document.querySelectorAll("[data-scope-hint]").forEach(function (h) { h.hidden = (h.getAttribute("data-scope-hint") === "agents") !== chosen; });
}

// User folder buttons add {users}/… to the paths (once).
document.addEventListener("click", function (e) {
  var p = e.target.getAttribute && e.target.getAttribute("data-userpath");
  if (!p) return;
  var form = e.target.closest("form");
  var paths = form && form.querySelector("textarea[name=paths]");
  if (!paths) return;
  var have = paths.value.split("\n").map(function (l) { return l.trim(); }).filter(Boolean);
  if (have.indexOf(p) < 0) have.push(p);
  paths.value = have.join("\n");
  paths.focus();
});

document.addEventListener("click", function (e) {
  if (e.target.id !== "pvehost-fill") return;
  var form = e.target.closest("form");
  var agentSel = document.getElementById("agent_sel");
  var paths = form && form.querySelector("textarea[name=paths]");
  if (!paths || !agentSel) return;
  paths.value = "/etc\n/var/lib/pve-cluster\n/root";
  var name = form.querySelector("input[name=name]");
  if (name && !name.value) name.value = e.target.getAttribute("data-name") + " " + agentSel.options[agentSel.selectedIndex].text;
  paths.focus();
});

document.addEventListener("change", function (e) {
  if (e.target.hasAttribute && e.target.hasAttribute("data-kindsel")) syncJobKind();
  if (e.target.id === "agent_sel") syncPVEHostHint();
  if (e.target.id === "agent_sel") syncGroupChoice();
  if (e.target.id === "agent_sel") syncJobKind();
  if (e.target.id === "group_scope") syncGroupScope();
  if (e.target.id === "agent_sel") renderDiskPicker();
  if (e.target.id === "agent_sel") renderVMPicker();
  // Ticking a VM while "All VMs" is chosen means "only these"; with "all
  // except" the ticked VMs are the exceptions.
  if (e.target.name === "vms") { var all = document.querySelector("input[name=vm_mode][value=all]"), s = document.querySelector("input[name=vm_mode][value=selected]"); if (all && all.checked && s) s.checked = true; }
  if (e.target.name === "image_disk") syncDiskChoice();
  if (e.target.id === "restore_agent") renderRestoreDisks();
});
onContent(function () {
  renderDiskPicker();
  renderVMPicker();
  syncPVEHostHint();
  syncJobKind();
  syncGroupChoice();
  syncGroupScope();
  renderRestoreDisks();
});

// "Select all" checkbox: <input type="checkbox" data-checkall="name">
document.addEventListener("change", function (e) {
  var name = e.target.getAttribute && e.target.getAttribute("data-checkall");
  if (!name) return;
  document.querySelectorAll('input[name="' + name + '"]').forEach(function (c) { c.checked = e.target.checked; });
});

// Sidebar toggle on small screens: <button data-toggle="#side">
document.addEventListener("click", function (e) {
  var btn = e.target.closest && e.target.closest("[data-toggle]");
  if (btn) {
    var el = document.querySelector(btn.getAttribute("data-toggle"));
    if (el) el.classList.toggle("open");
    return;
  }
  var side = document.getElementById("side");
  if (side && side.classList.contains("open") && !side.contains(e.target)) side.classList.remove("open");
});

// Print buttons: <button data-print>
document.addEventListener("click", function (e) {
  if (e.target.closest && e.target.closest("[data-print]")) window.print();
});

// Selects that submit their form on change: <select data-autosubmit>
document.addEventListener("change", function (e) {
  if (e.target.hasAttribute && e.target.hasAttribute("data-autosubmit")) e.target.form.submit();
});

// A number field in the label of a radio choice picks that choice when it is
// used: <label><input type="radio"> text <input data-picks-radio></label>
document.addEventListener("focusin", function (e) {
  if (!e.target.hasAttribute || !e.target.hasAttribute("data-picks-radio")) return;
  var r = e.target.closest("label").querySelector("input[type=radio]");
  if (r) r.checked = true;
});

// Report period: show the date fields only for a custom range.
function syncPeriod() {
  var sel = document.getElementById("period");
  if (!sel) return;
  document.querySelectorAll("[data-custom]").forEach(function (el) {
    el.hidden = sel.value !== "custom";
    el.querySelectorAll("input").forEach(function (i) { i.disabled = el.hidden; });
  });
}
document.addEventListener("change", function (e) { if (e.target.id === "period") syncPeriod(); });
onContent(syncPeriod);

// Calendar: "+N more" shows all entries of a day; click again to collapse.
document.addEventListener("click", function (e) {
  var btn = e.target.closest && e.target.closest("[data-expand]");
  if (!btn) return;
  var day = btn.closest(".calday");
  var open = day.classList.toggle("expanded");
  btn.setAttribute("aria-expanded", open ? "true" : "false");
  if (!btn.dataset.label) btn.dataset.label = btn.textContent;
  btn.textContent = open ? "show less" : btn.dataset.label;
});

// Filter bars: text search and kind chips over the rows of a table.
onContent(function () { document.querySelectorAll("[data-filter-table]").forEach(function (bar) {
  var table = document.getElementById(bar.getAttribute("data-filter-table"));
  if (!table) return;
  var input = bar.querySelector("[data-filter-text]");
  var kind = "";
  var empty = bar.parentNode.querySelector("[data-filter-empty]");
  function apply() {
    var q = (input && input.value || "").trim().toLowerCase();
    var shown = 0;
    table.querySelectorAll("tr[data-kind]").forEach(function (tr) {
      var kinds = tr.getAttribute("data-kind").split(" ");
      var ok = (!kind || kinds.indexOf(kind) >= 0) && (!q || tr.textContent.toLowerCase().indexOf(q) >= 0);
      tr.toggleAttribute("data-filtered", !ok);
      tr.hidden = !ok;
      if (ok) shown++;
    });
    if (empty) empty.hidden = shown > 0;
    table.dispatchEvent(new CustomEvent("bz-filtered", { detail: { active: !!(kind || q) } }));
  }
  bar.querySelectorAll("[data-filter-kind]").forEach(function (b) {
    b.addEventListener("click", function () {
      kind = b.getAttribute("data-filter-kind");
      bar.querySelectorAll("[data-filter-kind]").forEach(function (x) { x.classList.toggle("on", x === b); });
      apply();
    });
  });
  if (input) input.addEventListener("input", apply);
}); });

// Microsoft 365 jobs: read the accounts and SharePoint sites of the tenant
// with the app of the form and tick them instead of typing addresses.
document.addEventListener("click", function (e) {
  var btn = e.target.closest && e.target.closest("[data-m365-load]");
  if (!btn) return;
  var box = btn.closest("[data-m365-pick]");
  var form = btn.closest("form");
  var list = box.querySelector("[data-m365-list]");
  var body = new URLSearchParams();
  ["m365_tenant", "m365_client", "m365_secret"].forEach(function (n) {
    var i = form.querySelector("[name=" + n + "]");
    body.append(n, i ? i.value : "");
  });
  body.append("job_id", box.getAttribute("data-job") || "");
  list.hidden = false;
  list.textContent = box.getAttribute("data-loading");
  btn.disabled = true;
  fetch("/jobs/m365-directory", { method: "POST", body: body, credentials: "same-origin" })
    .then(function (r) { return r.json(); })
    .then(function (d) { btn.disabled = false; m365List(box, form, list, d); })
    .catch(function (err) { btn.disabled = false; list.textContent = String(err); });
});

function m365List(box, form, list, d) {
  function el(tag, cls, text) {
    var x = document.createElement(tag);
    if (cls) x.className = cls;
    if (text) x.textContent = text;
    return x;
  }
  function lines(ta) {
    return ta.value.split(/\r?\n/).map(function (s) { return s.trim(); }).filter(Boolean);
  }
  function norm(s) { return s.toLowerCase().replace(/\/+$/, ""); }
  list.textContent = "";
  if (d.error) { list.appendChild(el("p", "flash err", d.error)); return; }
  if (d.rights_error) { list.appendChild(el("p", "callout warn", d.rights_error)); }
  group(d.accounts, d.accounts_error, "m365_users", box.getAttribute("data-accounts"));
  group(d.sites, d.sites_error, "m365_sites", box.getAttribute("data-sites"));
  // Each group follows its choice: with "all", ticks mark what is backed up
  // and unticked entries go to the exclusions; with "list", only the ticked
  // ones are backed up.
  function group(items, err, field, title) {
    var sec = el("div", "", "");
    list.appendChild(sec);
    function mode() {
      var r = form.querySelector("[name=" + field + "_mode]:checked");
      return r ? r.value : "list";
    }
    form.querySelectorAll("[name=" + field + "_mode]").forEach(function (r) {
      r.addEventListener("change", render);
    });
    render();
    function render() {
      sec.textContent = "";
      sec.appendChild(el("h4", "", title));
      if (err) { sec.appendChild(el("p", "muted small", err)); return; }
      if (!items || !items.length) { sec.appendChild(el("p", "muted small", box.getAttribute("data-empty"))); return; }
      var all = mode() === "all";
      var ta = form.querySelector("[name=" + field + (all ? "_exclude" : "") + "]");
      sec.appendChild(el("p", "muted small", box.getAttribute(all ? "data-hint-all" : "data-hint-list")));
      var bar = el("div", "actions", "");
      var filter = el("input", "", "");
      filter.type = "search";
      filter.placeholder = box.getAttribute("data-filter");
      var selAll = el("button", "secondary", box.getAttribute("data-select-all"));
      var selNone = el("button", "secondary", box.getAttribute("data-select-none"));
      selAll.type = selNone.type = "button";
      bar.appendChild(selAll);
      bar.appendChild(selNone);
      sec.appendChild(filter);
      sec.appendChild(bar);
      var wrap = el("div", "disks", "");
      var known = items.map(function (it) { return norm(it.id); });
      var listed = lines(ta).map(norm);
      items.forEach(function (it) {
        var lab = el("label", "check", "");
        var cb = el("input", "", "");
        cb.type = "checkbox";
        cb.value = it.id;
        var inList = listed.indexOf(norm(it.id)) >= 0;
        cb.checked = all ? !inList : inList;
        lab.appendChild(cb);
        lab.appendChild(document.createTextNode(" " + it.id + (it.name && it.name.toLowerCase() !== it.id.toLowerCase() ? " — " + it.name : "")));
        if (it.note) { lab.appendChild(document.createTextNode(" ")); lab.appendChild(el("small", "", it.note)); }
        cb.addEventListener("change", sync);
        wrap.appendChild(lab);
      });
      sec.appendChild(wrap);
      // The textarea keeps typed entries that are not in the list.
      function sync() {
        var v = lines(ta).filter(function (x) { return known.indexOf(norm(x)) < 0; });
        wrap.querySelectorAll("input").forEach(function (c) { if (c.checked !== all) v.push(c.value); });
        ta.value = v.join("\n");
      }
      function setVisible(on) {
        wrap.querySelectorAll("label").forEach(function (l) { if (!l.hidden) l.querySelector("input").checked = on; });
        sync();
      }
      selAll.addEventListener("click", function () { setVisible(true); });
      selNone.addEventListener("click", function () { setVisible(false); });
      filter.addEventListener("input", function () {
        var q = filter.value.toLowerCase();
        wrap.querySelectorAll("label").forEach(function (l) { l.hidden = !!q && l.textContent.toLowerCase().indexOf(q) < 0; });
      });
    }
  }
}

// Microsoft 365 jobs: show the exclusions or the list that belong to the
// chosen "all" or "only these" option.
function syncM365Modes() {
  document.querySelectorAll("[data-m365-group]").forEach(function (g) {
    var r = g.querySelector("input[type=radio]:checked");
    var m = r ? r.value : "list";
    g.querySelectorAll("[data-m365-mode]").forEach(function (el) { el.hidden = el.getAttribute("data-m365-mode") !== m; });
  });
}
onContent(syncM365Modes);
document.addEventListener("change", function (e) {
  if (e.target.closest && e.target.closest("[data-m365-group]")) syncM365Modes();
});

// ---- Proxmox restore: storages and options that fit the chosen guest

function syncPVERestore(form) {
  var opt = form.querySelector("select[name=vmid]");
  opt = opt && opt.options[opt.selectedIndex];
  if (!opt) return;
  var lxc = opt.getAttribute("data-type") === "lxc";
  var files = opt.hasAttribute("data-files");
  var st = form.querySelector("select[name=storage]");
  if (st) {
    Array.prototype.forEach.call(st.options, function (o) {
      if (!o.value || !o.hasAttribute("data-st")) return; // agents before 0.53 report names only
      var ok = lxc ? o.hasAttribute("data-cts") && (files ? o.getAttribute("data-st") === "zfspool" : o.getAttribute("data-st") !== "zfspool")
                   : o.hasAttribute("data-vms");
      o.disabled = o.hidden = !ok;
    });
    if (st.selectedOptions[0] && st.selectedOptions[0].disabled) st.value = "";
  }
  form.querySelectorAll("[data-vm-only]").forEach(function (l) {
    var i = l.querySelector("input");
    l.hidden = lxc;
    if (i) { i.disabled = lxc; if (lxc && i.checked) form.querySelector("input[name=id_mode][value=next]").checked = true; }
  });
  var hint = form.querySelector("[data-lxc-files-hint]");
  if (hint) hint.hidden = !files;
}
document.addEventListener("change", function (e) {
  var form = e.target.closest && e.target.closest("form[data-pve-restore]");
  if (form && e.target.name === "vmid") syncPVERestore(form);
});
onContent(function () {
  document.querySelectorAll("form[data-pve-restore]").forEach(syncPVERestore);
});

// ---- Restore to another hypervisor (0.74): the storages, ESXi hosts,
// controllers and adapter models of the chosen target only.

function syncCrossRestore(form) {
  var sel = form.querySelector("select[name=cross_target]");
  var opt = sel && sel.options[sel.selectedIndex];
  if (!opt) return;
  var platform = opt.getAttribute("data-platform"), target = opt.value;
  var show = function (el, ok) {
    el.hidden = !ok;
    if (el.tagName === "OPTION" || el.tagName === "OPTGROUP") el.disabled = !ok;
    el.querySelectorAll("select").forEach(function (s) { s.disabled = !ok; });
  };
  form.querySelectorAll("[data-cross-only]").forEach(function (el) {
    show(el, el.getAttribute("data-cross-only").split(" ").indexOf(platform) >= 0);
  });
  form.querySelectorAll("[data-cross-for]").forEach(function (el) {
    show(el, el.getAttribute("data-cross-for") === target);
  });
  // "Automatic" says what the chosen platform picks for Linux and Windows.
  form.querySelectorAll("option[data-auto-label]").forEach(function (o) {
    o.textContent = o.getAttribute("data-auto-" + platform) || o.getAttribute("data-auto-label");
  });
  form.querySelectorAll("select").forEach(function (s) {
    var o = s.options[s.selectedIndex];
    if (s !== sel && o && (o.disabled || (o.parentNode && o.parentNode.disabled))) s.value = "";
  });
}
document.addEventListener("change", function (e) {
  var form = e.target.closest && e.target.closest("form[data-cross-restore]");
  if (form && e.target.name === "cross_target") syncCrossRestore(form);
});
onContent(function () {
  document.querySelectorAll("form[data-cross-restore]").forEach(syncCrossRestore);
});

// ---- SQL restore (#145): the new database's name follows the chosen
// database ("<database>_restored") until the user types another one, and
// the button repeats what is restored where.

function syncSQLRestore(form, typing) {
  var db = form.querySelector("select[name=database]");
  var name = form.querySelector("input[name=target]");
  var btn = form.querySelector("button[data-sql-restore]");
  if (!db || !name || !btn) return;
  var cluster = db.value === "(cluster)";
  var auto = cluster ? "" : db.value + "_restored";
  // Still the name the page or this script put in (or empty): follow the
  // database. A name typed (or filled in by the browser) stays, and the
  // button shows it.
  var prev = name.getAttribute("data-auto");
  if (prev === null) prev = name.defaultValue;
  if (name.value === prev || (name.value === "" && !typing)) name.value = auto;
  name.setAttribute("data-auto", auto);
  var mode = form.querySelector("input[name=target_mode]:checked");
  var isNew = !mode || mode.value === "new";
  name.disabled = cluster || !isNew;
  if (!btn.hasAttribute("data-label")) btn.setAttribute("data-label", btn.textContent);
  var fill = function (s, target) { return s.split("{db}").join(db.value).split("{name}").join(target); };
  var target = isNew ? name.value.trim() : db.value;
  if (cluster || (isNew && target === "")) btn.textContent = btn.getAttribute("data-label");
  else btn.textContent = fill(btn.getAttribute(isNew ? "data-new" : "data-original"), target);
  var replace = form.querySelector("input[name=replace]");
  if (replace && replace.checked && !cluster && target !== "") form.setAttribute("data-confirm", fill(btn.getAttribute("data-replace"), target));
  else form.removeAttribute("data-confirm");
}
function sqlRestoreForm(el) {
  var form = el.closest && el.closest("form");
  return form && form.querySelector("button[data-sql-restore]") ? form : null;
}
document.addEventListener("change", function (e) {
  var form = sqlRestoreForm(e.target);
  if (form) syncSQLRestore(form, e.target.name === "target");
});
document.addEventListener("input", function (e) {
  var form = sqlRestoreForm(e.target);
  if (form && e.target.name === "target") syncSQLRestore(form, true);
});
onContent(function () {
  document.querySelectorAll("button[data-sql-restore]").forEach(function (b) { syncSQLRestore(b.form, false); });
});

// Row menus (⋯): the open menu is placed with position: fixed next to its
// button, so a table's scroll container cannot cut it off, and it opens
// upwards when there is no room below. One menu at a time; a click
// elsewhere, Escape, scrolling or resizing closes it.
(function () {
  var props = ["position", "left", "top", "right", "bottom"];
  function closeMenus(except) {
    document.querySelectorAll("details.row-menu[open]").forEach(function (d) {
      if (d !== except) d.open = false;
    });
  }
  function place(d) {
    var m = d.querySelector(".menu");
    if (!m) return;
    props.forEach(function (p) { m.style.removeProperty(p); });
    if (!d.open) return;
    var s = d.querySelector("summary").getBoundingClientRect();
    m.style.position = "fixed";
    m.style.right = "auto";
    m.style.bottom = "auto";
    var w = m.offsetWidth, h = m.offsetHeight;
    var left = Math.max(8, Math.min(s.right - w, window.innerWidth - w - 8));
    var top = s.bottom + 4;
    if (top + h > window.innerHeight - 8 && s.top - h - 4 >= 8) top = s.top - h - 4;
    m.style.left = left + "px";
    m.style.top = top + "px";
  }
  document.addEventListener("toggle", function (e) {
    var d = e.target;
    if (!d.classList || !d.classList.contains("row-menu")) return;
    if (d.open) closeMenus(d);
    place(d);
  }, true);
  document.addEventListener("click", function (e) {
    if (!e.target.closest || !e.target.closest("details.row-menu")) closeMenus(null);
  });
  document.addEventListener("keydown", function (e) {
    if (e.key === "Escape") closeMenus(null);
  });
  window.addEventListener("scroll", function () { closeMenus(null); }, true);
  window.addEventListener("resize", function () { closeMenus(null); });
})();

// Session end (#153): a signed-in page knows how long its session lasts
// without activity (data-session-left, milliseconds) and shows the sign-in
// page as soon as it is over, so nothing stays on the screen; after the
// sign-in the console comes back to this page (data-session-next).
// Before leaving, the page asks /session/left: another tab may have kept
// the session alive. That question never counts as a failed sign-in and
// does not extend the session. Tabs share a newer end (and a sign-out)
// through localStorage, so they seldom need to ask.
(function () {
  var KEY = "bz-session-end";
  var MAX = 6 * 3600 * 1000; // look at the clock again at least this often
  // Only a path on this console (the console checks it as well).
  function local(p) { return /^\/(?![\/\\])/.test(p || "") && !/[\\\u0000-\u001f\u007f]/.test(p); }
  function shared() {
    try { return Number(localStorage.getItem(KEY)) || 0; } catch (e) { return 0; }
  }
  function share(v) {
    try { localStorage.setItem(KEY, String(v)); } catch (e) { /* private mode */ }
  }
  function signedIn(b) {
    var end = Date.now() + Number(b.getAttribute("data-session-left"));
    var next = b.getAttribute("data-session-next") || "";
    var timer = null, asking = false, gone = false;
    share(end);
    function arm() {
      clearTimeout(timer);
      // One second after the end, so the console sees it ended too.
      var d = end - Date.now() + 1000;
      timer = setTimeout(due, Math.max(0, Math.min(d, MAX)));
    }
    function due() {
      if (gone) return;
      if (Date.now() < end) { arm(); return; }
      ask();
    }
    function ended() {
      gone = true;
      clearTimeout(timer);
      // Take the data off the screen at once, then sign in again.
      document.querySelectorAll("body > *").forEach(function (el) { el.remove(); });
      location.replace("/login" + (local(next) ? "?next=" + encodeURIComponent(next) : ""));
    }
    function ask() {
      if (asking || gone) return;
      asking = true;
      fetch("/session/left", { credentials: "same-origin", cache: "no-store" })
        .then(function (r) { return r.ok ? r.json() : null; })
        .then(function (j) {
          asking = false;
          if (j && typeof j.left === "number") {
            if (j.left <= 0) { ended(); return; }
            end = Date.now() + j.left;
            share(end);
          } else {
            end = Date.now() + 60000; // the console did not answer: again in a minute
          }
          arm();
        })
        .catch(function () { asking = false; end = Date.now() + 60000; arm(); });
    }
    window.addEventListener("storage", function (e) {
      if (e.key !== KEY || gone) return;
      var v = Number(e.newValue) || 0;
      if (v > Date.now()) { end = v; arm(); } else { ask(); } // signed out in another tab
    });
    document.addEventListener("visibilitychange", function () {
      if (document.visibilityState !== "visible") return;
      var v = shared();
      if (v > end) end = v;
      due();
    });
    // A page shown again from the back/forward cache may belong to a
    // session that has ended since.
    window.addEventListener("pageshow", function (e) { if (e.persisted) ask(); });
    arm();
  }
  // The sign-in page: it tells the other tabs that the session may have
  // ended (after a sign-out they ask and leave at once; a session still
  // valid answers with its end). When another tab signs in, it goes on to
  // the page this one was showing.
  function signIn(form) {
    share(0);
    window.addEventListener("storage", function (e) {
      if (e.key !== KEY || (Number(e.newValue) || 0) <= Date.now()) return;
      var n = form.querySelector("input[name=next]");
      location.replace(n && local(n.value) ? n.value : "/");
    });
  }
  document.addEventListener("DOMContentLoaded", function () {
    var b = document.body;
    if (b && Number(b.getAttribute("data-session-left")) > 0) { signedIn(b); return; }
    var f = document.querySelector("form[data-login]");
    if (f) signIn(f);
  });
})();

// Job forms keep what was entered when the console sends them back with an
// error (#160), e.g. a missing or wrong two-factor code: right before a
// <form data-keep-form> is sent, its values go to sessionStorage (this tab
// only). The next page takes them out again at once; it puts them back
// only when it shows an error and has the same form. Passwords, codes,
// secrets and hidden fields are never kept.
(function () {
  var KEY = "bz-keep-form";
  var MAX_AGE = 10 * 60 * 1000;
  var SKIP_TYPES = ["hidden", "password", "file", "submit", "button", "reset", "image"];
  var SENSITIVE = /pass|secret|token|key|code|otp|reauth|credential/i;
  function checkable(i) { return i.type === "checkbox" || i.type === "radio"; }
  function keepable(i) {
    if (!i.name || ["INPUT", "SELECT", "TEXTAREA"].indexOf(i.tagName) < 0) return false;
    if (SKIP_TYPES.indexOf(i.type) >= 0) return false;
    if (/password|one-time-code/i.test(i.getAttribute("autocomplete") || "")) return false;
    // A ticked box says nothing secret (e.g. keep_host_keys); a typed value
    // of a field named like a credential is never kept.
    return checkable(i) || !SENSITIVE.test(i.name);
  }
  // Keys: a box by name, value and disk (the partition boxes of the disk
  // picker share values); other fields by name and position.
  function keys(form) {
    var seen = {}, out = [];
    Array.prototype.forEach.call(form.elements, function (i) {
      if (!keepable(i)) return;
      var k;
      if (checkable(i)) k = "c\n" + i.name + "\n" + i.value + "\n" + (i.getAttribute("data-disk") || "");
      else { seen[i.name] = (seen[i.name] || 0) + 1; k = "v\n" + i.name + "\n" + seen[i.name]; }
      out.push([k, i]);
    });
    return out;
  }
  function save(form) {
    var fields = {};
    keys(form).forEach(function (p) {
      var i = p[1];
      if (i.disabled) return; // not sent, so nothing to keep
      if (checkable(i)) fields[p[0]] = i.checked;
      else if (i.tagName === "SELECT") fields[p[0]] = Array.prototype.filter.call(i.options, function (o) { return o.selected; }).map(function (o) { return o.value; });
      else fields[p[0]] = i.value;
    });
    try {
      sessionStorage.setItem(KEY, JSON.stringify({ form: form.getAttribute("data-keep-form"), action: form.getAttribute("action"), at: Date.now(), fields: fields }));
    } catch (e) { /* private mode or full */ }
  }
  function apply(form, fields) {
    keys(form).forEach(function (p) {
      if (!Object.prototype.hasOwnProperty.call(fields, p[0])) return;
      var i = p[1], v = fields[p[0]];
      if (checkable(i)) i.checked = !!v;
      else if (i.tagName === "SELECT") {
        var vals = Array.isArray(v) ? v : [];
        var have = Array.prototype.filter.call(i.options, function (o) { return vals.indexOf(o.value) >= 0; });
        if (!have.length) return; // the choice is gone: keep the page's
        Array.prototype.forEach.call(i.options, function (o) { o.selected = have.indexOf(o) >= 0; });
      } else if (typeof v === "string") i.value = v;
    });
  }
  function fire(el) { if (el) el.dispatchEvent(new Event("change", { bubbles: true })); }
  function restore(form, fields) {
    apply(form, fields);
    // The choices that show, hide or draw other parts of the form (agent,
    // kind, scope); then the values again for the parts drawn anew (disks,
    // partitions, VMs), and the rest of the form follows.
    fire(form.querySelector("#agent_sel"));
    fire(form.querySelector("#group_scope"));
    fire(form.querySelector("input[name=kind]:checked"));
    apply(form, fields);
    [syncKind, syncSched, syncJobKind, syncGroupScope, syncDiskChoice, syncM365Modes, syncPVEHostHint].forEach(function (f) { f(); });
  }
  document.addEventListener("submit", function (e) {
    var form = e.target;
    if (e.defaultPrevented || !form.hasAttribute || !form.hasAttribute("data-keep-form")) return;
    save(form);
  });
  document.addEventListener("DOMContentLoaded", function () {
    var kept = null;
    try {
      kept = JSON.parse(sessionStorage.getItem(KEY) || "null");
      sessionStorage.removeItem(KEY);
    } catch (e) { return; }
    if (!kept || !kept.fields || Date.now() - Number(kept.at) > MAX_AGE) return;
    if (!new URLSearchParams(location.search).has("err") || !document.querySelector(".flash.err")) return;
    var form = Array.prototype.filter.call(document.querySelectorAll("form[data-keep-form]"), function (f) {
      return f.getAttribute("data-keep-form") === kept.form && f.getAttribute("action") === kept.action;
    })[0];
    if (!form) return;
    var fold = form.closest("details");
    if (fold) fold.open = true; // the form of a folded section, e.g. a scheduled report
    restore(form, kept.fields);
  });
})();

// File inputs show the console's own button (in its language) and the name
// of the chosen file next to it (#179).
document.addEventListener("change", function (e) {
  var t = e.target;
  if (!t.matches || !t.matches(".filepick input[type=file]")) return;
  var out = t.parentNode.querySelector(".filepick-name");
  if (!out) return;
  var names = Array.prototype.map.call(t.files || [], function (f) { return f.name; });
  out.textContent = names.length ? names.join(", ") : out.getAttribute("data-none");
});

// Settings forms (#176): show only the fields of the chosen option.
// data-showfor="name=value1 value2" shows an element while the form's
// control "name" (radio buttons, a select or a check box: "on" when ticked)
// has one of the values. Hidden fields are not disabled: the form still
// sends them, so saving never wipes the settings of another option.
function syncShowFor(form) {
  form.querySelectorAll("[data-showfor]").forEach(function (el) {
    var spec = el.getAttribute("data-showfor"), eq = spec.indexOf("=");
    var name = spec.slice(0, eq), values = spec.slice(eq + 1).split(" ");
    var ctl = form.elements[name], cur = null;
    if (!ctl) return;
    if (ctl.length !== undefined && !ctl.tagName) { // radio buttons
      for (var i = 0; i < ctl.length; i++) if (ctl[i].checked) cur = ctl[i].value;
    } else if (ctl.type === "checkbox") {
      cur = ctl.checked ? (ctl.value || "on") : "";
    } else {
      cur = ctl.value;
    }
    if (cur === null) return; // nothing chosen: keep everything visible
    el.hidden = values.indexOf(cur) < 0;
  });
}
document.addEventListener("change", function (e) {
  var f = e.target.form;
  if (f && f.querySelector("[data-showfor]")) syncShowFor(f);
});
onContent(function () {
  document.querySelectorAll("form").forEach(function (f) {
    if (f.querySelector("[data-showfor]")) syncShowFor(f);
  });
});

// Long lists grouped by agent (#206): <button data-group-toggle="ID"> for a
// table or list whose rows carry data-group. On from data-group-many rows on
// until somebody chooses; the choice and the closed groups are remembered in
// this browser. Without scripts the plain list stays.
onContent(function () { document.querySelectorAll("[data-group-toggle]").forEach(function (btn) {
  var id = btn.getAttribute("data-group-toggle");
  var box = document.getElementById(id);
  if (!box) return;
  var rows = Array.prototype.slice.call(box.querySelectorAll("[data-group]"));
  var names = [];
  rows.forEach(function (r) { var n = r.getAttribute("data-group"); if (names.indexOf(n) < 0) names.push(n); });
  if (names.length < Number(btn.getAttribute("data-group-min") || 2)) return; // nothing to group
  names.sort(function (a, b) { return a.localeCompare(b); });
  var parent = rows[0].parentNode;
  function load(k) { try { return JSON.parse(localStorage.getItem("bz-group-" + id + k)); } catch (e) { return null; } }
  function save(k, v) { try { localStorage.setItem("bz-group-" + id + k, JSON.stringify(v)); } catch (e) { /* private mode */ } }
  var on = load("");
  if (typeof on !== "boolean") on = rows.length >= Number(btn.getAttribute("data-group-many"));
  var closed = load("-closed");
  if (!Array.isArray(closed)) closed = [];
  var searching = false;
  var heads = {};
  names.forEach(function (n) {
    var table = parent.tagName !== "UL";
    var h = document.createElement(table ? "tr" : "li");
    h.className = "grouphead";
    var b = document.createElement("button");
    b.type = "button";
    b.append(n + " ", document.createElement("small"));
    if (table) {
      var td = document.createElement("td");
      td.colSpan = rows[0].cells.length;
      td.append(b);
      h.append(td);
    } else h.append(b);
    b.addEventListener("click", function () {
      var i = closed.indexOf(n);
      if (i < 0) closed.push(n); else closed.splice(i, 1);
      save("-closed", closed);
      show();
    });
    heads[n] = h;
  });
  function show() {
    names.forEach(function (n) {
      // A search opens every group: a hit must not stay hidden.
      var open = !on || searching || closed.indexOf(n) < 0, hits = 0;
      rows.forEach(function (r) {
        if (r.getAttribute("data-group") !== n) return;
        var hit = !r.hasAttribute("data-filtered");
        if (hit) hits++;
        r.hidden = !hit || !open;
      });
      heads[n].hidden = !hits;
      heads[n].querySelector("button").setAttribute("aria-expanded", String(open));
      heads[n].querySelector("small").textContent = "(" + hits + ")";
    });
  }
  function arrange() {
    btn.classList.toggle("on", on);
    btn.setAttribute("aria-pressed", String(on));
    if (on) names.forEach(function (n) {
      parent.append(heads[n]);
      rows.forEach(function (r) { if (r.getAttribute("data-group") === n) parent.append(r); });
    }); else {
      names.forEach(function (n) { heads[n].remove(); });
      rows.forEach(function (r) { parent.append(r); });
    }
    show();
  }
  btn.addEventListener("click", function () { on = !on; save("", on); arrange(); });
  box.addEventListener("bz-filtered", function (e) { searching = e.detail.active; show(); });
  btn.hidden = false;
  if (on) arrange();
}); });

// Security keys and passkeys (WebAuthn): the page's form carries the key's
// answer in a hidden field; the console checks it.
(function () {
  function b64(buf) {
    var s = "";
    new Uint8Array(buf).forEach(function (c) { s += String.fromCharCode(c); });
    return btoa(s).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
  }
  function bytes(s) {
    var bin = atob(s.replace(/-/g, "+").replace(/_/g, "/"));
    return Uint8Array.from(bin, function (c) { return c.charCodeAt(0); });
  }
  function ids(list) { return list.map(function (c) { return { type: c.type, id: bytes(c.id) }; }); }
  function ask(form, url, run) {
    form.addEventListener("submit", function (e) {
      if (form.hasAttribute("data-key-done")) return;
      e.preventDefault();
      var error = form.querySelector("[data-key-error]");
      var btn = form.querySelector("button");
      function fail(text) { btn.disabled = false; error.textContent = text; error.hidden = false; }
      error.hidden = true;
      if (!window.PublicKeyCredential || !navigator.credentials) { fail(form.getAttribute("data-unsupported")); return; }
      btn.disabled = true;
      fetch(url, { method: "POST", credentials: "same-origin" }).then(function (r) {
        if (r.status === 401) { location.href = "/login"; }
        if (!r.ok) throw new Error(String(r.status));
        return r.json();
      }).then(run).then(function () {
        form.setAttribute("data-key-done", "");
        form.submit();
      }).catch(function () { fail(form.getAttribute("data-failed")); });
    });
  }
  document.addEventListener("DOMContentLoaded", function () {
    document.querySelectorAll("[data-key-login]").forEach(function (form) {
      ask(form, "/login/2fa/key/start", function (o) {
        return navigator.credentials.get({ publicKey: { challenge: bytes(o.challenge), rpId: o.rp_id, allowCredentials: ids(o.allow), userVerification: "discouraged", timeout: 120000 } }).then(function (c) {
          form.elements.assertion.value = JSON.stringify({ id: b64(c.rawId), client_data: b64(c.response.clientDataJSON),
            authenticator_data: b64(c.response.authenticatorData), signature: b64(c.response.signature) });
        });
      });
    });
    document.querySelectorAll("[data-key-add]").forEach(function (form) {
      ask(form, "/account/2fa/key/start", function (o) {
        return navigator.credentials.create({ publicKey: { challenge: bytes(o.challenge), rp: { id: o.rp_id, name: o.rp_name },
          user: { id: bytes(o.user_id), name: o.user_name, displayName: o.user_name },
          pubKeyCredParams: o.algs.map(function (a) { return { type: "public-key", alg: a }; }), excludeCredentials: ids(o.exclude),
          authenticatorSelection: { residentKey: "discouraged", userVerification: "discouraged" }, attestation: "none", timeout: 120000 } }).then(function (c) {
          form.elements.registration.value = JSON.stringify({ id: b64(c.rawId), client_data: b64(c.response.clientDataJSON), attestation: b64(c.response.attestationObject) });
        });
      });
    });
  });
})();
