(() => {
  const manager = window.pushManager;
  if (!(matchMedia("(display-mode: standalone)").matches || navigator.standalone === true) ||
      !manager || !window.Notification) return;

  const panel = document.getElementById("approval-notifications");
  const enable = panel.querySelector("[data-enable]");
  const disable = panel.querySelector("[data-disable]");
  const status = panel.querySelector("[role=status]");
  const storageKey = "dev-env-approval-push";
  let phoneID, saved = false, busy = false;

  function bytes(value) {
    return Uint8Array.from(atob(value.replace(/-/g, "+").replace(/_/g, "/")), c => c.charCodeAt(0));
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
      method: "POST", body: form, credentials: "same-origin", redirect: "error", cache: "no-store"
    });
  }

  enable.addEventListener("click", async () => {
    if (busy) return;
    busy = true;
    show("Turning on notifications…");
    let message;
    try {
      if (!phoneID) {
        const id = btoa(String.fromCharCode(...crypto.getRandomValues(new Uint8Array(16))));
        const value = id.replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
        localStorage.setItem(storageKey, value);
        phoneID = value;
      }
      const subscription = await manager.subscribe({
        userVisibleOnly: true, applicationServerKey: bytes(panel.dataset.key)
      });
      const response = await save(subscription);
      if (response.status === 204) {
        localStorage.setItem(storageKey, phoneID + ".on");
        saved = true;
      } else {
        message = response.status === 409 ?
          "Three phones are already signed up. Turn off notifications on one and try again." :
          "Notifications could not be turned on. Try again.";
      }
    } catch {
      message = "Notifications could not be turned on. Try again.";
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

  try {
    const value = localStorage.getItem(storageKey) || "";
    const [id, marker] = value.split(".");
    if (/^[A-Za-z0-9_-]{22}$/.test(id)) {
      phoneID = id;
      if (marker === "on") {
        busy = true;
        manager.getSubscription().then(subscription => {
          saved = !!subscription;
        }, () => {}).finally(() => {
          busy = false;
          show();
        });
      }
    }
    panel.hidden = false;
    show();
  } catch {
  }
})();
