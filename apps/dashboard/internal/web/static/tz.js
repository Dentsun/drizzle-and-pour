// Tells the server the browser's time zone, so times and day labels (Today, Yesterday) are the viewer's own. It sets the
// tz cookie and loads the page again once when the zone is new or has changed.
(function () {
  var zone;
  try {
    zone = Intl.DateTimeFormat().resolvedOptions().timeZone;
  } catch (e) {
    return;
  }
  var cookie = "tz=" + zone;
  if (!zone || document.cookie.split("; ").indexOf(cookie) !== -1) {
    return;
  }
  document.cookie = cookie + "; Path=/; Max-Age=31536000; SameSite=Lax" + (location.protocol === "https:" ? "; Secure" : "");
  // With cookies blocked the cookie is not there to be read, and loading again would only repeat this.
  if (document.cookie.split("; ").indexOf(cookie) !== -1) {
    // A GET, not reload(): a page that answered a form post (a log-in error) must not send the form, password included, again.
    location.replace(location.href);
  }
})();
