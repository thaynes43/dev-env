(() => {
  const openRequests = document.getElementById("open-requests");
  let lastSeen = document.visibilityState === "visible" ? Date.now() : null;
  let firstPageShow = true;
  let leaving = false;
  let returning;

  function cancelReturn() {
    clearTimeout(returning);
    returning = undefined;
  }

  function onResume() {
    if (leaving || document.visibilityState !== "visible" || returning !== undefined) return;
    const now = Date.now();
    if (lastSeen !== null && now - lastSeen > 5000) {
      returning = setTimeout(() => {
        returning = undefined;
        if (!leaving && document.visibilityState === "visible") window.location.replace(openRequests.href);
      }, 3000);
    }
    lastSeen = now;
  }

  document.addEventListener("visibilitychange", () => {
    if (document.visibilityState === "visible") {
      onResume();
    } else {
      lastSeen = Date.now();
      cancelReturn();
    }
  });
  window.navigation?.addEventListener("navigate", cancelReturn);
  window.addEventListener("pagehide", () => {
    leaving = true;
    lastSeen = Date.now();
    cancelReturn();
  });
  window.addEventListener("pageshow", event => {
    leaving = false;
    if (!firstPageShow || event.persisted) onResume();
    firstPageShow = false;
  });
})();
