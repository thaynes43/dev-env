"use strict";

const byID = (id) => document.getElementById(id);
const { screen, return: target, openHref, phoneHref, retrySeconds, retryWaitMillis } = document.body.dataset;
const feedback = byID("feedback");
const cancel = byID("cancel");
const retry = byID("retry");
const reopen = byID("reopen");
const list = byID("feedback-list");
const endGrant = byID("end-grant");
const signIn = byID("sign-in");
const unlock = byID("unlock");
const setup = byID("setup");
const activity = byID("activity");
const feedbackPrimary = byID("feedback-primary");
let busy = false;
let prompt = null;
let retryTimer;

function show(title, message, options = {}) {
  byID("feedback-title").textContent = title;
  byID("feedback-text").textContent = message;
  const feedbackTime = byID("feedback-time");
  feedbackTime.hidden = !options.time;
  if (options.time) {
    const time = feedbackTime.querySelector("time");
    time.dateTime = options.time;
    time.textContent = formatTime(options.time);
  }
  cancel.hidden = !options.cancel;
  retry.hidden = !options.retry;
  reopen.hidden = !options.reopen;
  list.hidden = !options.list;
  endGrant.hidden = !options.endGrant;
  feedbackPrimary.hidden = !options.primary;
  feedbackPrimary.textContent = options.primary?.label || "";
  feedbackPrimary.onclick = options.primary?.action || null;
  feedback.hidden = false;
  activity.textContent = [title, message, options.time && formatTime(options.time)].filter(Boolean).join(" ");
  feedback.focus({ preventScroll: true });
  if (options.keepFacts) {
    document.querySelector(".approval-facts").scrollIntoView({ block: "start" });
  } else {
    feedback.scrollIntoView({ block: "nearest" });
  }
}

function hideFeedback() {
  feedback.hidden = true;
  activity.textContent = "";
}

function api(path, csrf, body, signal) {
  const options = { headers: { Accept: "application/json" }, cache: "no-store", signal };
  if (csrf !== undefined) {
    options.method = "POST";
    options.headers["Content-Type"] = "application/json";
    options.headers["X-CSRF-Token"] = csrf;
    options.body = JSON.stringify(body);
  }
  return fetch(path, options).then(async (response) => ({
    ok: response.ok,
    status: response.status,
    data: await response.json().catch(() => null),
  }));
}

async function bootstrap(signal) {
  const result = await api("/auth/bootstrap", undefined, undefined, signal);
  if (!result.ok || !result.data?.csrf) throw new Error("bootstrap");
  return result.data.csrf;
}

function fromBase64(value) {
  return Uint8Array.from(atob(value.replaceAll("-", "+").replaceAll("_", "/")), (char) => char.charCodeAt(0));
}

function toBase64(value) {
  const bytes = Array.from(new Uint8Array(value), (byte) => String.fromCharCode(byte));
  return btoa(bytes.join("")).replaceAll("+", "-").replaceAll("/", "_").replace(/=+$/, "");
}

function credentialOptions(publicKey, registering) {
  const parse = registering ? "parseCreationOptionsFromJSON" : "parseRequestOptionsFromJSON";
  if (typeof PublicKeyCredential[parse] === "function") return PublicKeyCredential[parse](publicKey);
  const options = { ...publicKey, challenge: fromBase64(publicKey.challenge) };
  if (registering) options.user = { ...publicKey.user, id: fromBase64(publicKey.user.id) };
  for (const field of ["allowCredentials", "excludeCredentials"]) {
    if (options[field]) options[field] = options[field].map((item) => ({ ...item, id: fromBase64(item.id) }));
  }
  return options;
}

function credentialJSON(credential, registering) {
  if (typeof credential.toJSON === "function") return credential.toJSON();
  const r = credential.response;
  const response = { clientDataJSON: toBase64(r.clientDataJSON) };
  if (registering) {
    response.attestationObject = toBase64(r.attestationObject);
    if (r.getTransports) response.transports = r.getTransports();
  } else {
    response.authenticatorData = toBase64(r.authenticatorData);
    response.signature = toBase64(r.signature);
    response.userHandle = r.userHandle ? toBase64(r.userHandle) : null;
  }
  return {
    id: credential.id,
    rawId: toBase64(credential.rawId),
    type: credential.type,
    response,
    clientExtensionResults: credential.getClientExtensionResults(),
  };
}

function signalPasskey(method, details) {
  try {
    PublicKeyCredential[method]?.(details)?.catch(() => {});
  } catch {
    // The browser or authenticator can decline without affecting sign-in.
  }
}

function signalAcceptedPasskey(rpId, userId, credentialId) {
  // Each enrollment has a distinct user handle and exactly one credential.
  if (userId) {
    signalPasskey("signalAllAcceptedCredentials", { rpId, userId, allAcceptedCredentialIds: [credentialId] });
  }
}

function browserLabel() {
  const ua = navigator.userAgent;
  const deviceNames = [
    [/iPhone/, "iPhone"], [/iPad/, "iPad"], [/Android/, "Android"],
    [/Macintosh/, "Mac"], [/Windows/, "Windows"], [/Linux/, "Linux"],
  ];
  const browserNames = [
    [/Edg(?:e|A|iOS)?\//, "Edge"], [/SamsungBrowser\//, "Samsung Internet"],
    [/(?:Firefox|FxiOS)\//, "Firefox"], [/(?:Chrome|CriOS)\//, "Chrome"],
    [/Version\/.*Safari\//, "Safari"],
  ];
  const desktopModeIPad = navigator.platform === "MacIntel" && navigator.maxTouchPoints > 1;
  const device = desktopModeIPad ? "iPad" : deviceNames.find(([pattern]) => pattern.test(ua))?.[1] || "Phone";
  const browser = browserNames.find(([pattern]) => pattern.test(ua))?.[1];
  return browser ? device + ", " + browser : device;
}

function supportsPasskeys() {
  return Boolean(window.PublicKeyCredential && navigator.credentials);
}

function interrupted(error) {
  return ["AbortError", "NotAllowedError", "NotFoundError", "InvalidStateError"].includes(error?.name);
}

function temporarilyUnavailable(message) {
  if (!navigator.onLine) {
    show("You’re offline", "Reconnect to the internet, then try again.");
    return;
  }
  show("Try again in a moment", message);
}

function navigateBackToRequest(value = target) {
  if (value !== target || !target.startsWith("/") || target.startsWith("//")) {
    show("Open the original link", "Open the original request link to continue.");
    return;
  }
  location.replace(target);
}

function requireActivePrompt(operation) {
  if (operation.signal.aborted) throw new DOMException("Canceled", "AbortError");
}

function waitAFewSeconds(message, options) {
  show("Wait a few seconds", message, options);
}

function offerSignIn(title, message) {
  if (unlock) unlock.hidden = true;
  if (signIn) signIn.hidden = true;
  if (setup) setup.hidden = true;
  const instruction = byID("unlock-instruction");
  if (instruction) instruction.hidden = true;
  show(title, message, { primary: { label: "Sign in again", action: startSignIn } });
}

async function openPhone(automatic = false) {
  if (busy || (automatic && prompt)) return;
  if (!supportsPasskeys()) {
    show("Face ID is unavailable here", "Open the original link in a browser that supports passkeys.");
    return;
  }

  prompt?.abort();
  const operation = new AbortController();
  const { signal } = operation;
  prompt = operation;
  if (!automatic) {
    busy = true;
    show("Opening with Face ID", "Use this phone’s passkey to continue.", { cancel: true });
  }
  try {
    // A stale challenge gets one fresh start. A second refusal requires
    // another tap.
    for (let attempt = 0; attempt < 2; attempt++) {
      const csrf = await bootstrap(signal);
      const begin = await api("/phone/open/begin", csrf, {}, signal);
      requireActivePrompt(operation);
      if (begin.data?.state === "try-again") continue;
      if (begin.status === 429) {
        waitAFewSeconds("Then choose Open with Face ID.");
        return;
      }
      if (!begin.ok) throw new Error("open challenge");

      const options = begin.data.options.publicKey;
      const credential = await navigator.credentials.get({
        publicKey: credentialOptions(options, false), signal,
      });
      requireActivePrompt(operation);
      if (!credential) throw new DOMException("Canceled", "AbortError");
      busy = true;
      if (!automatic) show("Opening your request", "Wait while this phone is checked.", { cancel: true });
      const finish = await api("/phone/open/finish", csrf, {
        challenge: begin.data.challenge, credential: credentialJSON(credential, false),
      }, signal);
      requireActivePrompt(operation);
      if (finish.data?.state === "try-again") {
        show("Opening with Face ID", "Use this phone’s passkey to continue.", { cancel: true });
        continue;
      }
      if (finish.ok) {
        signalAcceptedPasskey(options.rpId, finish.data?.phone, credential.id);
        navigateBackToRequest();
      } else if (finish.data?.state === "phone-refused") {
        signalPasskey("signalUnknownCredential", { rpId: options.rpId, credentialId: credential.id });
        offerSignIn("This phone can’t open requests", "Sign in again to set up access on this phone.");
      } else if (finish.status === 429) {
        waitAFewSeconds("Then choose Open with Face ID.");
      } else {
        temporarilyUnavailable("Sign-in may be temporarily unavailable. Try Open with Face ID again.");
      }
      return;
    }
    show("Try Face ID again", "Choose Open with Face ID to start again.", {
      primary: unlock ? undefined : { label: "Open with Face ID", action: () => openPhone() },
    });
  } catch (error) {
    if (prompt !== operation) return;
    if (interrupted(error)) {
      show("Face ID didn’t finish", "Choose Open with Face ID to try again.", {
        primary: unlock ? undefined : { label: "Open with Face ID", action: () => openPhone() },
      });
    } else {
      temporarilyUnavailable("Check your connection and try Open with Face ID again.");
    }
  } finally {
    if (prompt === operation) {
      prompt = null;
      busy = false;
    }
  }
}

async function startSignIn() {
  if (busy) return;
  prompt?.abort();
  const operation = new AbortController();
  const { signal } = operation;
  prompt = operation;
  busy = true;
  show("Opening sign-in", "Sign in to manage the phones you use for approvals.", { cancel: true });
  try {
    const result = await api("/auth/login", await bootstrap(signal), { return: target === phoneHref ? openHref : target }, signal);
    requireActivePrompt(operation);
    if (result.status === 429) {
      waitAFewSeconds("Then choose Sign in again.");
    } else if (result.ok && result.data?.authorizationURL) {
      location.assign(result.data.authorizationURL);
      return;
    } else {
      throw new Error("login");
    }
  } catch (error) {
    if (interrupted(error)) {
      show("Sign-in canceled", "You can try again.");
    } else {
      temporarilyUnavailable("Sign-in may be temporarily unavailable.");
    }
  }
  if (signIn?.hidden || !signIn) {
    feedbackPrimary.hidden = false;
    feedbackPrimary.textContent = "Sign in again";
    feedbackPrimary.onclick = startSignIn;
  }
  prompt = null;
  busy = false;
}

function alreadySetUp() {
  setup.hidden = true;
  show("This phone is already set up", "Open your request with the passkey on this phone.", {
    primary: { label: "Open with Face ID", action: () => openPhone() },
  });
}

async function setupPhone() {
  if (busy) return;
  if (!supportsPasskeys()) {
    show("Face ID is unavailable here", "Open the original link in a browser that supports passkeys. Then sign in again.", { reopen: true });
    return;
  }
  busy = true;
  const operation = new AbortController();
  const { signal } = operation;
  prompt = operation;
  show("Set up Face ID", "Use this phone’s passkey to open and approve requests.", { cancel: true });
  try {
    const csrf = byID("setup-token").value;
    const begin = await api("/phone/setup/begin", csrf, {}, signal);
    requireActivePrompt(operation);
    if (begin.data?.state === "phone-limit") {
      location.reload();
      return;
    }
    if (begin.status === 429) {
      waitAFewSeconds("Then choose Use Face ID on this phone.");
      return;
    }
    if (begin.status === 403) {
      offerSignIn("Setup timed out", "Sign in again to finish setting up this phone.");
      return;
    }
    if (!begin.ok) throw new Error("setup challenge");
    const options = begin.data.options.publicKey;
    const credential = await navigator.credentials.create({
      publicKey: credentialOptions(options, true), signal,
    });
    requireActivePrompt(operation);
    if (!credential) throw new DOMException("Canceled", "AbortError");
    show("Finishing setup", "Wait while this phone is checked.");
    const finish = await api("/phone/setup/finish", csrf, {
      phone: options.user.id, challenge: begin.data.challenge, credential: credentialJSON(credential, true), label: browserLabel(),
    }, signal);
    if (finish.ok) {
      signalAcceptedPasskey(options.rp.id, finish.data?.phone, credential.id);
      navigateBackToRequest(finish.data?.return || target);
    } else if (finish.data?.state === "phone-limit") {
      location.reload();
    } else if (finish.data?.state === "already-set-up") {
      alreadySetUp();
    } else if (finish.data?.state === "setup-notice-limit") {
      show("Setup couldn’t finish", "Too many phones were set up today. Try again tomorrow.", { reopen: true });
    } else if (finish.data?.state === "setup-notice-unavailable") {
      show("Setup couldn’t finish", "Couldn't set up this phone. Nothing was added. Try again later.", { reopen: true });
    } else if (finish.status === 429) {
      waitAFewSeconds("Then choose Use Face ID on this phone.");
    } else {
      show("Setup couldn’t finish", "Try setting up this phone again.", { reopen: true });
    }
  } catch (error) {
    if (error?.name === "InvalidStateError") {
      alreadySetUp();
    } else if (interrupted(error)) {
      show("Face ID didn’t finish", "Choose Use Face ID on this phone to try again.");
    } else {
      temporarilyUnavailable("Check your connection, then try setting up this phone again.");
    }
  } finally {
    prompt = null;
    busy = false;
  }
}

const answer = byID("answer");
const approve = byID("approve");
const deny = byID("deny");
let retryDecision = document.body.dataset.retryDecision;
let terminal = false;

function lockAnswerActions(locked) {
  for (const button of [approve, deny]) {
    if (button) button.disabled = locked;
  }
}

function hideAnswerActions() {
  for (const button of [approve, deny]) {
    if (button) button.hidden = true;
  }
  const footer = document.querySelector(".footer");
  if (footer) footer.hidden = true;
}

function offerRetry(decision, delay) {
  retryDecision = decision;
  hideAnswerActions();
  retry.textContent = decision === "approve" ? "Send Approve again" : "Send Deny again";
  retry.disabled = delay > 0;
  clearTimeout(retryTimer);
  if (delay > 0) {
    retryTimer = setTimeout(() => {
      retry.disabled = false;
      byID("activity").textContent = "You can send the same answer again now.";
    }, delay);
  }
}

function answerUnconfirmed(decision) {
  offerRetry(decision, Number(retrySeconds) * 1000);
  show("Answer not confirmed", navigator.onLine
    ? "Wait a moment, then send the same answer again."
    : "Reconnect to the internet, then send the same answer again.", { retry: true });
}

function waitToAnswer(decision) {
  if (retryDecision) {
    offerRetry(decision, 1500);
    waitAFewSeconds("Then send the same answer again.", { retry: true });
  } else {
    waitAFewSeconds("Then try sending your answer again.");
  }
}

function formatTime(value) {
  const parts = new Intl.DateTimeFormat("en-US", {
    timeZone: "America/New_York", day: "numeric", month: "short", year: "numeric",
    hour: "numeric", minute: "2-digit", hour12: true, timeZoneName: "short",
  }).formatToParts(new Date(value));
  const fields = Object.fromEntries(parts.map(({ type, value }) => [type, value]));
  return fields.day + " " + fields.month + " " + fields.year + ", " + fields.hour + ":" + fields.minute +
    " " + fields.dayPeriod.toLowerCase() + " " + fields.timeZoneName;
}

function showRecorded(ask, ownAnswer) {
  terminal = true;
  hideAnswerActions();
  const decision = ask.answer.approved === true ? "Approved" : "Denied";
  const time = Number.isNaN(Date.parse(ask.answer.answeredAt)) ? undefined : ask.answer.answeredAt;
  show(ownAnswer ? decision + ". Your answer is saved." : "Already answered",
    ownAnswer ? "You can close this page." : decision + ".", { list: true, time });
}

async function checkCurrent(digest, decision, signal) {
  const current = await api(target, undefined, undefined, signal).catch(() => null);
  if (signal?.aborted) throw new DOMException("Canceled", "AbortError");
  if (current?.ok && current.data?.digest !== digest) {
    terminal = true;
    hideAnswerActions();
    show("Request changed", "Open it again and review the new details before you answer.", { reopen: true });
  } else if (current?.data?.state === "answered" && current.data.ask?.answer) {
    showRecorded(current.data.ask, false);
  } else if (current?.data?.state === "withdrawn" && current.data.ask?.closure?.reason === "requester-ended") {
    terminal = true;
    hideAnswerActions();
    show("Request closed", "The agent has finished. This request no longer needs an answer.", { list: true });
  } else if (["expired", "withdrawn"].includes(current?.data?.state)) {
    terminal = true;
    hideAnswerActions();
    const expired = current.data.state === "expired";
    show(expired ? "Request expired" : "Request withdrawn",
      expired ? "Ask the agent for a new request if it still needs an answer." : "The agent took this request back.", { list: true });
  } else if (current?.status === 429) {
    waitToAnswer(decision);
  } else if (current?.status === 403) {
    terminal = true;
    hideAnswerActions();
    show("Open this request again", "This phone needs to be unlocked or set up again.", { reopen: true });
  } else if (current?.status === 404) {
    terminal = true;
    hideAnswerActions();
    show("Request not found", "Check the original link or look in Open requests.", { list: true });
  } else if (retryDecision) {
    answerUnconfirmed(decision);
  } else {
    show("Couldn’t send your answer", "Open the request again. Check your connection if it won’t open.", { reopen: true });
  }
}

async function sendAnswer(decision) {
  if (busy || terminal || (retryDecision && retryDecision !== decision)) return;
  if (decision === "approve" && !supportsPasskeys()) {
    show("Face ID is unavailable here", "Open the original link in a browser that supports passkeys.", { reopen: true });
    return;
  }
  busy = true;
  lockAnswerActions(true);
  const pending = byID("pending-answer");
  if (pending) pending.hidden = true;
  const fields = new FormData(answer);
  const csrf = fields.get("csrf");
  const digest = fields.get("digest");
  const body = { digest, decision };
  let submitted = false;
  const operation = decision === "approve" ? new AbortController() : null;
  const signal = operation?.signal;
  try {
    if (decision === "approve") {
      prompt = operation;
      byID("question-detail").open = false;
      show("Approve with Face ID", "Use Face ID to confirm this approval.", { cancel: true, keepFacts: true });
      const begin = await api(target + "/challenge", csrf, { digest }, signal);
      requireActivePrompt(operation);
      if (begin.status === 429) {
        waitToAnswer(decision);
        return;
      }
      if (!begin.ok) {
        await checkCurrent(digest, decision, signal);
        return;
      }
      const credential = await navigator.credentials.get({
        publicKey: credentialOptions(begin.data.options.publicKey, false), signal: operation.signal,
      });
      if (!credential || operation.signal.aborted) throw new DOMException("Canceled", "AbortError");
      body.challenge = begin.data.challenge;
      body.credential = credentialJSON(credential, false);
    }
    show("Sending your answer", "Wait for confirmation.");
    submitted = true;
    const result = await api(target + "/answer", csrf, body, signal);
    if (result.ok && result.data?.answer?.approved === (decision === "approve")) {
      showRecorded(result.data, true);
    } else if (result.data?.state === "approve-pending") {
      terminal = true;
      hideAnswerActions();
      show("Couldn’t send Deny", result.data.message, { reopen: true });
    } else if (result.status === 429) {
      waitToAnswer(decision);
    } else if (result.status >= 500 || result.ok) {
      answerUnconfirmed(decision);
    } else {
      await checkCurrent(digest, decision, signal);
    }
  } catch (error) {
    if (submitted) {
      answerUnconfirmed(decision);
    } else if (interrupted(error)) {
      if (retryDecision) {
        offerRetry(decision, 0);
        show("Face ID didn’t finish", "You can send the same answer again.", { retry: true });
      } else {
        show("Face ID didn’t finish", "Choose Approve to try again, or choose Deny.");
      }
    } else if (retryDecision) {
      answerUnconfirmed(decision);
    } else {
      temporarilyUnavailable("Check your connection and try answering again.");
    }
  } finally {
    prompt = null;
    busy = false;
    lockAnswerActions(terminal || Boolean(retryDecision));
  }
}

async function removePhone(button) {
  if (busy) return;
  const id = button.dataset.remove;
  if (screen === "phone" && id) {
    show("Sign in to remove this phone", "Sign in again to remove a different phone from your list.", {
      primary: { label: "Sign in again", action: startSignIn },
    });
    return;
  }
  busy = true;
  button.disabled = true;
  const ownPhone = screen === "phone";
  show(ownPhone ? "Removing this phone" : "Removing the phone", "Wait while the phone’s access is checked.");
  const endInAuthentik = "In Authentik’s Admin interface, open Directory, then Users. Open your account, choose Credentials / Tokens, then OAuth Refresh Tokens. Delete the tokens for Approvals.";
  try {
    const token = byID(ownPhone ? "remove-token" : "setup-token").value;
    const result = await api("/phone/remove", token, id ? { phone: id } : {});
    switch (result.data?.state) {
      case "removed":
        button.closest("li")?.remove();
        button.hidden = true;
        if (ownPhone) {
          offerSignIn("Phone removed", "This phone can no longer open or answer requests.");
        } else {
          show("Phone removed", "You can continue setup in this session.", {
            primary: { label: "Continue setup", action: () => location.reload() },
          });
        }
        break;
      case "removal-pending":
        button.firstElementChild.textContent = "Check removal again";
        show("Removal isn’t finished yet", "Removal will finish on its own. You can close this page. You can also end access in Authentik. " + endInAuthentik, { endGrant: true });
        break;
      case "removal-unproven":
        button.firstElementChild.textContent = "Check removal again";
        show("End this phone’s access in Authentik", "Removal couldn’t be confirmed. " + endInAuthentik, { endGrant: true });
        break;
      default:
        if (result.status === 403 && ownPhone) {
          show("Face ID is needed again", "Use Face ID again, then remove it.", {
            primary: { label: "Open with Face ID", action: () => openPhone() },
          });
        } else if (result.status === 403) {
          offerSignIn("Setup timed out", "Sign in again to remove a phone.");
        } else if (result.status === 429) {
          waitAFewSeconds("Then try removing the phone again.");
        } else {
          show("Removal couldn’t be confirmed", "Try removing the phone again. " + endInAuthentik, { endGrant: true });
        }
    }
  } catch {
    show("Removal couldn’t be confirmed", "Check your connection and try removing the phone again. " + endInAuthentik, { endGrant: true });
  } finally {
    busy = false;
    button.disabled = false;
  }
}

function retryLoginCallback(link) {
  const retry = () => {
    history.replaceState({ phoneLoginRetried: true }, "");
    location.reload();
  };
  link.addEventListener("click", (event) => {
    event.preventDefault();
    retry();
  });
  if (history.state?.phoneLoginRetried) return;
  byID("login-retry-message").textContent = "Trying again in three seconds.";
  activity.textContent = "Wait a few seconds. Trying again in three seconds.";
  link.hidden = true;
  const timer = setTimeout(retry, Number(retrySeconds) * 1000);
  window.addEventListener("pagehide", () => clearTimeout(timer), { once: true });
}

if (screen === "login-retry") retryLoginCallback(byID("login-retry"));
const questionDetail = byID("question-detail");
if (questionDetail) {
  const preview = byID("phone-title");
  // The browser can round the two heights in opposite directions.
  const update = () => { questionDetail.hidden = preview.scrollHeight <= preview.clientHeight + 1; };
  update();
  new ResizeObserver(update).observe(preview);
}

cancel.addEventListener("click", () => prompt?.abort());
retry.addEventListener("click", () => sendAnswer(retryDecision));
if (signIn) {
  signIn.addEventListener("click", startSignIn);
  signIn.disabled = false;
}
if (unlock) {
  unlock.addEventListener("click", () => openPhone());
  unlock.disabled = false;
  if (supportsPasskeys() && typeof PublicKeyCredential.isUserVerifyingPlatformAuthenticatorAvailable === "function") {
    PublicKeyCredential.isUserVerifyingPlatformAuthenticatorAvailable().then((available) => {
      if (available && document.visibilityState === "visible") openPhone(true);
    }).catch(() => {});
  }
}
if (setup) {
  setup.addEventListener("click", setupPhone);
  setup.disabled = false;
}
if (answer && deny) {
  answer.addEventListener("submit", (event) => {
    event.preventDefault();
    if (event.submitter === deny) sendAnswer("deny");
  });
}
if (approve) {
  approve.addEventListener("click", () => sendAnswer("approve"));
  approve.dataset.ready = "";
}
if (retryDecision && Number(retryWaitMillis) > 0) {
  lockAnswerActions(true);
  setTimeout(() => {
    lockAnswerActions(false);
    activity.textContent = "You can send the same answer again now.";
  }, Number(retryWaitMillis));
} else if (approve) {
  approve.disabled = false;
}
for (const button of document.querySelectorAll("[data-remove]")) {
  button.addEventListener("click", () => removePhone(button));
  button.disabled = false;
}
if (document.querySelector("main[autofocus]")) {
  document.querySelector("main").focus({ preventScroll: true });
}
window.addEventListener("offline", () => {
  if (!busy && !terminal && !retryDecision) show("You’re offline", "Reconnect to the internet, then try again.");
});
window.addEventListener("online", () => {
  if (byID("feedback-title").textContent === "You’re offline") hideFeedback();
});
window.addEventListener("pageshow", (event) => {
  if (event.persisted) location.reload();
});
