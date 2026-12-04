// menucheck: run in the browser on a console page (DevTools console, or a
// test tool that evaluates JavaScript). It opens every row menu (⋯) on the
// page one by one and reports a menu that leaves the window or is cut off
// by a scroll container around it. The result is a list of problems; an
// empty list means every menu shows completely.
//
// The UI walk (tools/uiwalk) does not run JavaScript and never opens a
// menu: the Agents page menu that was cut off with one agent (0.68–0.69.1)
// passed it. Run this on the Agents page with one agent, with many agents
// (last row), in a narrow window, and in both themes.
(async function () {
  var problems = [];
  var frame = function () { return new Promise(function (r) { setTimeout(r, 60); }); }; // not requestAnimationFrame: it waits forever in a hidden tab
  var menus = Array.prototype.slice.call(document.querySelectorAll("details.row-menu"));
  for (var i = 0; i < menus.length; i++) {
    var d = menus[i];
    d.scrollIntoView({ block: "nearest" });
    await frame();
    d.querySelector("summary").click();
    await frame();
    var m = d.querySelector(".menu");
    var r = m.getBoundingClientRect();
    var label = (d.closest("tr") && d.closest("tr").querySelector("a") || {}).textContent || ("menu " + (i + 1));
    if (r.width === 0 || r.height === 0) problems.push(label + ": the menu does not show");
    if (r.top < 0 || r.left < 0 || r.bottom > window.innerHeight || r.right > window.innerWidth) {
      problems.push(label + ": the menu leaves the window");
    }
    if (getComputedStyle(m).position !== "fixed") {
      for (var a = m.parentElement; a && a !== document.body; a = a.parentElement) {
        var cs = getComputedStyle(a);
        if (/(auto|scroll|hidden|clip)/.test(cs.overflowX + cs.overflowY)) {
          var b = a.getBoundingClientRect();
          if (r.top < b.top || r.left < b.left || r.bottom > b.bottom || r.right > b.right) {
            problems.push(label + ": the menu is cut off by " + a.tagName.toLowerCase() + "." + a.className);
            break;
          }
        }
      }
    }
    d.open = false;
    await frame();
  }
  return { menus: menus.length, problems: problems };
})();
