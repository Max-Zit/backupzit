// The theme picked with the moon button, set before the page is drawn: this
// small script is loaded in the head and not deferred, or a page in the dark
// theme would show white for a moment on a computer with a light one (#216).
(function () {
  var t = null;
  try { t = localStorage.getItem("bz-theme"); } catch (e) { /* private mode */ }
  if (t !== "light" && t !== "dark") return;
  document.documentElement.setAttribute("data-theme", t);
  var m = document.querySelector('meta[name="color-scheme"]');
  if (m) m.setAttribute("content", t); // the colour of the page before its styles are there
})();
