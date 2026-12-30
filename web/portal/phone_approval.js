"use strict";

const byID = (id) => document.getElementById(id);
const { screen, return: target, retrySeconds, retryWaitMillis } = document.body.dataset;
const feedback = byID("feedback");
const cancel = byID("cancel");
const retry = byID("retry");
const reopen = byID("reopen");
const list = byID("feedback-list");
const endGrant = byID("end-grant");
const signIn = byID("sign-in");
let busy = false;
let prompt = null;
let retryTimer;
let bootstrapPromise;
let openingOptions;
let openingOptionsPromise;

function show(title, message, options = {}) {
  byID("feedback-title").textContent = title;
  byID("feedback-text").textContent = message;
  cancel.hidden = !options.cancel;
  retry.hidden = !options.retry;
  reopen.hidden = !options.reopen;
  list.hidden = !options.list;
  endGrant.hidden = !options.endGrant;
  feedback.hidden = false;
  feedback.focus({ preventScroll: true });
  feedback.scrollIntoView({ block: "nearest" });
}

function hideFeedback() {
  feedback.hidden = true;
}

function api(path, csrf, body) {
  const options = { headers: { Accept: "application/json" }, cache: "no-store" };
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

function bootstrap() {
  if (!bootstrapPromise) {
    bootstrapPromise = api("/auth/bootstrap").then((result) => {
      if (!result.ok || !result.data?.csrf) throw new Error("bootstrap");
      return result.data.csrf;
    }).catch((error) => {
      bootstrapPromise = undefined;
      throw error;
    });
  }
  return bootstrapPromise;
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

function prepareOpening() {
  if (!openingOptionsPromise) {
    openingOptionsPromise = bootstrap().then(async (csrf) => {
      const begin = await api("/phone/open/begin", csrf, {});
      if (!begin.ok) {
        if (begin.status === 403) bootstrapPromise = undefined;
        throw new Error("open challenge");
      }
      const publicKey = begin.data.options.publicKey;
      openingOptions = {
        csrf, challenge: begin.data.challenge, publicKey,
        expiresAt: performance.now() + Math.max(0, publicKey.timeout - 1000),
      };
      return openingOptions;
    }).finally(() => { openingOptionsPromise = undefined; });
  }
  return openingOptionsPromise;
}

function requireActivePrompt(operation) {
  if (operation.signal.aborted) throw new DOMException("Canceled", "AbortError");
}

async function openPhone(automatic = false) {
  if (busy || (automatic && prompt)) return;
  if (!supportsPasskeys()) {
    show("Face ID is unavailable here", "Open the original link in a browser that supports passkeys.");
    return;
  }

  if (prompt) prompt.abort();
  const operation = new AbortController();
  prompt = operation;
  if (!automatic) {
    busy = true;
    show("Opening with Face ID", "Use this phone’s passkey to continue.", { cancel: true });
  }
  try {
    const options = openingOptions?.expiresAt > performance.now() ? openingOptions : await prepareOpening();
    requireActivePrompt(operation);
    const credential = await navigator.credentials.get({
      publicKey: credentialOptions(options.publicKey, false), signal: operation.signal,
    });
    requireActivePrompt(operation);
    if (!credential) throw new DOMException("Canceled", "AbortError");
    if (prompt !== operation) return;
    busy = true;
    openingOptions = undefined;
    if (!automatic) show("Opening your request", "Wait while this phone is checked.");
    const finish = await api("/phone/open/finish", options.csrf, {
      challenge: options.challenge, credential: credentialJSON(credential, false),
    });
    if (finish.ok) {
      navigateBackToRequest();
    } else if (finish.status === 403) {
      bootstrapPromise = undefined;
      signIn.hidden = false;
      show("This phone can’t open requests", "Its setup may have ended or been removed. Sign in to use this phone again.");
    } else if (!automatic) {
      temporarilyUnavailable("Sign-in may be temporarily unavailable. Try Open with Face ID again.");
    }
  } catch (error) {
    if (!automatic && interrupted(error)) {
      signIn.hidden = false;
      show("Face ID didn’t finish", "Try again. If this phone has no passkey for approvals, sign in to set it up.");
    } else if (!automatic) {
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
  if (prompt) prompt.abort();
  prompt = null;
  busy = true;
  show("Opening sign-in", "After you sign in, set up Face ID to return to this request.");
  try {
    const result = await api("/auth/login", await bootstrap(), { return: target });
    if (!result.ok || !result.data?.authorizationURL) throw new Error("login");
    location.assign(result.data.authorizationURL);
  } catch {
    temporarilyUnavailable("Sign-in may be temporarily unavailable. Choose Sign in to set up this phone to try again.");
    busy = false;
  }
}

async function setupPhone() {
  if (busy) return;
  if (!supportsPasskeys()) {
    show("Face ID is unavailable here", "Open the original link in a browser that supports passkeys. Then sign in again.", { reopen: true });
    return;
  }
  busy = true;
  const operation = new AbortController();
  prompt = operation;
  show("Set up Face ID", "Use this phone’s passkey to open and approve requests.", { cancel: true });
  try {
    const csrf = byID("setup-token").value;
    const begin = await api("/phone/setup/begin", csrf, {});
    if (!begin.ok) {
      show("Setup couldn’t start", "Open the request and sign in again. If you have three devices set up, remove one first.", { reopen: true });
      return;
    }
    const options = begin.data.options.publicKey;
    const credential = await navigator.credentials.create({
      publicKey: credentialOptions(options, true), signal: operation.signal,
    });
    requireActivePrompt(operation);
    if (!credential) throw new DOMException("Canceled", "AbortError");
    show("Finishing setup", "Wait while this phone is checked.");
    const finish = await api("/phone/setup/finish", csrf, {
      phone: options.user.id, challenge: begin.data.challenge, credential: credentialJSON(credential, true),
    });
    if (finish.ok) {
      navigateBackToRequest(finish.data?.return || target);
    } else {
      show("Setup couldn’t finish", "Open the request again. Sign in again if asked. If you have three devices set up, remove one first.", { reopen: true });
    }
  } catch (error) {
    if (interrupted(error)) {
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

function showRecorded(ask, ownAnswer) {
  terminal = true;
  hideAnswerActions();
  const decision = ask.answer.approved === true ? "Approved" : "Denied";
  const at = Date.parse(ask.answer.answeredAt);
  const when = Number.isNaN(at) ? "" : " " + new Intl.DateTimeFormat(undefined, {
    dateStyle: "medium", timeStyle: "short",
  }).format(at) + ".";
  show(ownAnswer ? decision : "Already answered",
    (ownAnswer ? "" : decision + ". ") + "The operator recorded the answer." + when, { list: true });
}

async function checkCurrent(digest, decision) {
  const current = await api(target).catch(() => null);
  if (current?.ok && current.data?.digest !== digest) {
    terminal = true;
    hideAnswerActions();
    show("Request changed", "Open it again and review the new details before you answer.", { reopen: true });
  } else if (current?.data?.state === "answered" && current.data.ask?.answer) {
    showRecorded(current.data.ask, false);
  } else if (["expired", "withdrawn"].includes(current?.data?.state)) {
    terminal = true;
    hideAnswerActions();
    const expired = current.data.state === "expired";
    show(expired ? "Request expired" : "Request withdrawn",
      expired ? "Ask the agent for a new request if it still needs an answer." : "The agent took this request back.", { list: true });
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

function approvalDescription() {
  const question = byID("phone-title").textContent.trim();
  const label = Array.from(document.querySelectorAll(".facts dt")).find((item) => ["Target", "Pod"].includes(item.textContent));
  return label ? question + " · " + label.nextElementSibling.textContent.trim() : question;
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
  try {
    if (decision === "approve") {
      const operation = new AbortController();
      prompt = operation;
      show("Approve with Face ID", approvalDescription(), { cancel: true });
      const begin = await api(target + "/challenge", csrf, { digest });
      if (operation.signal.aborted) throw new DOMException("Canceled", "AbortError");
      if (!begin.ok) {
        await checkCurrent(digest, decision);
        return;
      }
      const credential = await navigator.credentials.get({
        publicKey: credentialOptions(begin.data.options.publicKey, false), signal: operation.signal,
      });
      if (!credential || operation.signal.aborted) throw new DOMException("Canceled", "AbortError");
      body.challenge = begin.data.challenge;
      body.credential = credentialJSON(credential, false);
    }
    show("Sending your answer", "Wait for the operator to confirm it.");
    submitted = true;
    const result = await api(target + "/answer", csrf, body);
    if (result.ok && result.data?.answer?.approved === (decision === "approve")) {
      showRecorded(result.data, true);
    } else if (result.status >= 500 || result.ok) {
      answerUnconfirmed(decision);
    } else {
      await checkCurrent(digest, decision);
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

async function removePhone() {
  if (busy) return;
  busy = true;
  const button = byID("remove");
  button.disabled = true;
  show("Removing this phone", "Wait while the phone’s access is checked.");
  const endInAuthentik = "In Authentik’s Admin interface, open Directory, then Users. Open your account and choose OAuth Refresh Tokens. Delete the tokens for Approvals.";
  try {
    const result = await api("/phone/remove", byID("remove-token").value, {});
    switch (result.data?.state) {
      case "removed":
        button.hidden = true;
        show("Phone removed", "This phone can no longer open or answer requests. Sign in to set it up again.", { list: true });
        break;
      case "removal-pending":
        button.textContent = "Check removal again";
        show("Removal isn’t finished yet", "Check again in a moment, or end access in Authentik. " + endInAuthentik, { endGrant: true });
        break;
      case "removal-unproven":
        button.textContent = "Check removal again";
        show("End this phone’s access in Authentik", "Removal couldn’t be confirmed. " + endInAuthentik, { endGrant: true });
        break;
      default:
        show("Removal couldn’t be confirmed", "Try removing this phone again. " + endInAuthentik, { endGrant: true });
    }
  } catch {
    show("Removal couldn’t be confirmed", "Check your connection and try removing this phone again. " + endInAuthentik, { endGrant: true });
  } finally {
    busy = false;
    button.disabled = false;
  }
}

cancel.addEventListener("click", () => prompt?.abort());
retry.addEventListener("click", () => sendAnswer(retryDecision));
if (screen === "unlock") {
  byID("unlock").hidden = false;
  byID("unlock").addEventListener("click", () => openPhone());
  signIn.addEventListener("click", startSignIn);
  if (supportsPasskeys() && typeof PublicKeyCredential.isUserVerifyingPlatformAuthenticatorAvailable === "function") {
    PublicKeyCredential.isUserVerifyingPlatformAuthenticatorAvailable().then((available) => {
      if (available && document.visibilityState === "visible") openPhone(true);
    }).catch(() => {});
  }
}
if (screen === "setup") {
  byID("setup").hidden = false;
  byID("setup").addEventListener("click", setupPhone);
}
if (approve) {
  approve.hidden = false;
  approve.addEventListener("click", () => sendAnswer("approve"));
}
if (answer && deny) {
  answer.addEventListener("submit", (event) => {
    event.preventDefault();
    if (event.submitter === deny) sendAnswer("deny");
  });
}
if (retryDecision && Number(retryWaitMillis) > 0) {
  lockAnswerActions(true);
  setTimeout(() => {
    lockAnswerActions(false);
    byID("activity").textContent = "You can send the same answer again now.";
  }, Number(retryWaitMillis));
}
if (byID("remove")) {
  byID("remove").hidden = false;
  byID("remove").addEventListener("click", removePhone);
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
