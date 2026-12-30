(() => {
  const manager = window.pushManager;
  if (!(matchMedia("(display-mode: standalone)").matches || navigator.standalone === true) ||
      !manager || !window.Notification) return;

  const panel = document.getElementById("approval-notifications");
  const enable = panel.querySelector("[data-enable]");
  const disable = panel.querySelector("[data-disable]");
  const status = panel.querySelector("[role=status]");
  const storageKey = "dev-env-approval-push";
  const hour = 60 * 60 * 1000;
  const serverKey = panel.dataset.key;
  let phoneID, saved = false, busy = false, replaceSubscription = false;
  const tryAgain = "Notifications could not be confirmed. Try again.";
  const gone = "This phone’s subscription is gone. Turn notifications on again.";

  function encode(value) {
    return btoa(String.fromCharCode(...new Uint8Array(value))).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
  }

  function messageFor(code) {
    if (code === 409) return "Three phones are already signed up. Turn off notifications on one and try again.";
    if (code === 410) return gone;
    return tryAgain;
  }

  function show(message) {
    const blocked = Notification.permission === "denied";
    enable.hidden = blocked || saved;
    disable.hidden = !phoneID;
    enable.disabled = disable.disabled = busy;
    status.textContent = blocked ? "Notifications are blocked in this phone’s settings." :
      (message || (saved ? "Notifications are on for this phone." : ""));
  }

  async function save(subscription) {
    const form = new URLSearchParams({ csrf: panel.dataset.csrf, phoneId: phoneID });
    if (subscription) {
      const { endpoint, keys } = subscription.toJSON();
      form.append("endpoint", endpoint);
      form.append("p256dh", keys.p256dh);
      form.append("auth", keys.auth);
    }
    return fetch(panel.dataset.action, {
      method: "POST", body: form, credentials: "same-origin", redirect: "error", cache: "no-store",
      signal: AbortSignal.timeout(20000)
    });
  }

  function remember(at, code) {
    localStorage.setItem(storageKey, [phoneID, "on", serverKey, at, code].join("."));
  }

  function usesCurrentKey(subscription, previousKey) {
    const subscribedKey = subscription.options?.applicationServerKey;
    return subscribedKey ? encode(subscribedKey) === serverKey : (!previousKey || previousKey === serverKey);
  }

  enable.addEventListener("click", async () => {
    if (busy) return;
    busy = true;
    show("Turning on notifications…");
    let message;
    try {
      if (!phoneID) {
        phoneID = encode(crypto.getRandomValues(new Uint8Array(16)));
        localStorage.setItem(storageKey, phoneID);
      }
      const [, , previousKey] = (localStorage.getItem(storageKey) || "").split(".");
      if (replaceSubscription || (previousKey && previousKey !== serverKey)) {
        const existing = await manager.getSubscription();
        if (existing && !await existing.unsubscribe()) throw new Error();
        localStorage.setItem(storageKey, phoneID);
        replaceSubscription = false;
      }
      const key = Uint8Array.from(atob(serverKey.replace(/-/g, "+").replace(/_/g, "/")), c => c.charCodeAt(0));
      const subscription = await manager.subscribe({ userVisibleOnly: true, applicationServerKey: key });
      const response = await save(subscription);
      if (response.status === 204) {
        remember(Date.now(), 204);
        saved = true;
      } else {
        message = messageFor(response.status);
      }
    } catch {
      message = tryAgain;
    } finally {
      busy = false;
      show(message);
    }
  });

  disable.addEventListener("click", async () => {
    if (busy || !phoneID) return;
    busy = true;
    show("Turning off notifications…");
    let message;
    try {
      const response = await save(null);
      if (response.status !== 204) throw new Error();
      saved = false;
      localStorage.setItem(storageKey, phoneID);
      const subscription = await manager.getSubscription();
      if (subscription) await subscription.unsubscribe();
      localStorage.removeItem(storageKey);
      phoneID = null;
      message = "Notifications are off for this phone.";
    } catch {
      message = "Turning off notifications could not be confirmed. Try again.";
    } finally {
      busy = false;
      show(message);
    }
  });

  async function refresh() {
    busy = true;
    show("Checking notifications…");
    let message;
    try {
      const subscription = await manager.getSubscription();
      const [, , previousKey, lastAttempt, lastCode] = (localStorage.getItem(storageKey) || "").split(".");
      if (!subscription || !usesCurrentKey(subscription, previousKey)) {
        replaceSubscription = !!subscription;
        message = gone;
        return;
      }
      const now = Date.now();
      if (previousKey === serverKey && lastAttempt && now - Number(lastAttempt) < hour) {
        saved = Number(lastCode) === 204;
        if (!saved) message = messageFor(Number(lastCode));
        return;
      }
      const response = await save(subscription);
      if (response.status === 204 || response.status === 409) remember(now, response.status);
      saved = response.status === 204;
      if (!saved) message = messageFor(response.status);
    } catch {
      message = tryAgain;
    } finally {
      busy = false;
      show(message);
    }
  }

  try {
    const [id, marker] = (localStorage.getItem(storageKey) || "").split(".");
    if (/^[A-Za-z0-9_-]{22}$/.test(id)) phoneID = id;
    panel.hidden = false;
    show();
    if (phoneID && marker === "on" && Notification.permission !== "denied") refresh();
  } catch {
  }
})();
