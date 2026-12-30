(() => {
  const openRequests = document.getElementById("open-requests");
  let shownAt = document.visibilityState === "visible" ? Date.now() : null;
  let firstPageShow = true;

  function returnWhenVisible() {
    if (document.visibilityState !== "visible") return;
    const now = Date.now();
    if (shownAt === null) {
      shownAt = now;
    } else if (now - shownAt > 5000) {
      window.location.replace(openRequests.href);
    }
  }

  document.addEventListener("visibilitychange", returnWhenVisible);
  window.addEventListener("pageshow", (event) => {
    if (!firstPageShow || event.persisted) returnWhenVisible();
    firstPageShow = false;
  });
})();
