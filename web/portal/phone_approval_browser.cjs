"use strict";

const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const playwright = require(process.env.PORTAL_PLAYWRIGHT_MODULE ||
  "/usr/local/lib/node_modules/@playwright/mcp/node_modules/playwright");
const chrome = process.env.CHROME_PATH ||
  "/opt/dev-env/ms-playwright/chromium-1247/chrome-linux64/chrome";
const fixture = JSON.parse(process.argv[2]);
const output = process.argv[3];
const engine = process.env.PHONE_BROWSER_ENGINE || "both";
const viewports = [{ width: 390, height: 844 }, { width: 320, height: 568 }]
  .filter(({ width }) => !process.env.PHONE_BROWSER_WIDTH || String(width) === process.env.PHONE_BROWSER_WIDTH);
const themes = ["light", "dark"].filter((theme) => !process.env.PHONE_BROWSER_THEME || theme === process.env.PHONE_BROWSER_THEME);
assert(viewports.length > 0 && themes.length > 0, "invalid viewport or color scheme selection");
const syntheticMissing = fixture.origin + fixture.list + "/ask-ffffffffffffffff";

async function control(action, query = {}) {
  const res = await fetch(fixture.control + "/" + action + "?" + new URLSearchParams(query), { method: "POST" });
  assert(res.ok, "fixture operation failed: " + action);
  return res.status === 204 ? null : res.json();
}

async function counts(name, writes, logins) {
  const state = await control("snapshot", { case: name });
  assert.equal(state.writes, writes, name + " operator writes");
  if (logins !== undefined) assert.equal(state.logins, logins, name + " Authentik starts");
  return state;
}

async function visit(page, name) {
  // Refill the read budget between scripted visits as reading a screen
  // would. The limiter scenario separately exhausts the real budget.
  await control("advance-read-window");
  await page.goto(fixture.origin + fixture.cases[name].Path);
}

async function heading(page, name) {
  await page.getByRole("heading", { name, exact: true }).waitFor({ timeout: 10000 });
  const announced = await page.evaluate((name) => {
    const result = document.getElementById("feedback");
    if (result.hidden || result.querySelector("h2").textContent !== name) return null;
    const activity = document.getElementById("activity");
    const message = document.getElementById("feedback-text").textContent;
    return {
      focus: result === document.activeElement,
      live: activity.getAttribute("aria-live"),
      text: activity.textContent.startsWith([name, message].join(" ")),
    };
  }, name);
  if (announced) assert.deepEqual(announced, { focus: true, live: "polite", text: true }, name + " result announcement");
}

async function onRequest(page, name) {
  await heading(page, fixture.cases[name].Title);
  assert.equal(page.url(), fixture.origin + fixture.cases[name].Path);
}

const button = (page, label) => page.getByRole("button", { name: label, exact: true });
const link = (page, label) => page.getByRole("link", { name: label, exact: true });
const removeCurrent = (page) => button(page, /^Remove this phone set up /);
const approveReceipt = "Approved. Your answer is saved.";
const denyReceipt = "Denied. Your answer is saved.";
const setupChoice = "First time on this phone? Set it up";
const setupNote = "Face ID or this phone's passcode both work. Your passkey may also be on your other devices, or with people you share passwords with. Anyone who can use it there can approve too.";
const setupFinished = "You will get a push that a phone was added.";
const deviceListNote = "Each entry is one passkey. Removing it stops it on every device that has it.";

async function expectReceipt(page, message) {
  await heading(page, message);
  assert(await page.getByText("You can close this page.", { exact: true }).isVisible());
  const time = page.locator("#feedback-time:not([hidden]) time, .outcome time");
  assert.match(await time.textContent(), /^\d{1,2} [A-Z][a-z]{2} \d{4}, \d{1,2}:\d{2} (?:am|pm) E[DS]T$/);
  assert.match(await page.locator("#activity").textContent(), /Your answer is saved\. You can close this page\./);
}

async function capture(page, browser, viewport, theme, state) {
  const target = path.join(output, browser, viewport.width + "x" + viewport.height, theme);
  fs.mkdirSync(target, { recursive: true });
  const layout = await page.evaluate(() => {
    const wide = document.documentElement.scrollWidth > innerWidth + 1 || Array.from(document.querySelectorAll(".viewport, .layout, main, .content, footer, .actions"))
      .some((element) => element.clientWidth > 0 && element.scrollWidth > element.clientWidth + 1);
    const short = Array.from(document.querySelectorAll("button, main a, summary"))
      .filter((element) => element.getClientRects().length && !element.closest("[hidden]"))
      .some((element) => element.getBoundingClientRect().height < 44);
    const tight = Array.from(document.querySelectorAll("#cancel, [data-remove], #retry, #pending-answer .button"))
      .filter((element) => element.getClientRects().length && !element.closest("[hidden]"))
      .some((element) => Number.parseFloat(getComputedStyle(element).paddingInlineStart) < 12);
    const scripts = Array.from(document.scripts, (script) => [script.getAttribute("src"), script.textContent.trim()]);
    const phoneDetection = document.querySelector('meta[name="format-detection"]')?.content;
    return { wide, short, tight, scripts, phoneDetection };
  });
  assert(!layout.wide, state + " has horizontal overflow");
  assert(!layout.short, state + " has a control under 44px");
  assert(!layout.tight, state + " has a small button without side padding");
  assert.deepEqual(layout.scripts, [["/phone/app.js", ""]]);
  assert.equal(layout.phoneDetection, "telephone=no");
  const fullPage = ["02-first-setup", "03-setup-finished", "05-phone-list"].includes(state);
  await page.screenshot({ path: path.join(target, state + ".png"), animations: "disabled", fullPage });
}

function assertPrivateContext(context) {
  const permitted = new Set([new URL(fixture.origin).hostname, "identity.approval.test"]);
  context.on("request", (request) => {
    const url = new URL(request.url());
    assert(permitted.has(url.hostname), "unexpected browser destination");
  });
}

function browserOptions(viewport, colorScheme) {
  return { viewport, colorScheme, ignoreHTTPSErrors: true, deviceScaleFactor: 1, hasTouch: true };
}

async function newPasskeyContext(browser, viewport, theme, manualOnly = true) {
  const context = await browser.newContext({
    ...browserOptions(viewport, theme),
    userAgent: "Mozilla/5.0 (iPhone; CPU iPhone OS 18_6 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.6 Mobile/15E148 Safari/604.1",
  });
  assertPrivateContext(context);
  // Select the explicit unlock path deterministically. Automatic unlocking is
  // exercised separately with the virtual platform authenticator.
  if (manualOnly) {
    await context.addInitScript(() => {
      if (window.PublicKeyCredential) PublicKeyCredential.isUserVerifyingPlatformAuthenticatorAvailable = async () => false;
    });
  }
  return newPasskeyPage(context);
}

async function newPasskeyPage(context) {
  const page = await context.newPage();
  page.setDefaultTimeout(8000);
  const session = await context.newCDPSession(page);
  await session.send("WebAuthn.enable");
  const { authenticatorId } = await session.send("WebAuthn.addVirtualAuthenticator", {
    options: {
      protocol: "ctap2",
      ctap2Version: "ctap2_1",
      transport: "internal",
      hasResidentKey: true,
      hasUserVerification: true,
      isUserVerified: true,
      automaticPresenceSimulation: true,
    },
  });
  const presence = (enabled) => session.send("WebAuthn.setAutomaticPresenceSimulation", { authenticatorId, enabled });
  return { context, page, presence, session, authenticatorId };
}

async function enroll(page, name, snap, options = {}) {
  await button(page, options.signIn || setupChoice).click();
  await heading(page, "Set up this phone");
  assert(await page.getByText(setupNote, { exact: true }).isVisible());
  assert(await page.getByText("Only set up a phone that is yours. Anyone who can unlock it can approve requests.").isVisible());
  assert(!await page.getByText(fixture.cases[name].Title, { exact: true }).isVisible());
  if (options.shot !== false) await snap(options.shot || "02-first-setup");
  const begin = page.waitForResponse((response) => response.url().endsWith("/phone/setup/begin"));
  await button(page, "Use Face ID on this phone").click();
  const { user } = (await (await begin).json()).options.publicKey;
  assert.match(user.name, /^Approvals, set up \d{1,2} [A-Z][a-z]{2} \d{4}$/);
  assert.equal(user.displayName, user.name);
  await onRequest(page, name);
  assert(await page.getByText(setupFinished, { exact: true }).isVisible());
}

async function withoutPasskey(page, presence, snap) {
  await presence(false);
  await button(page, "Open with Face ID").click();
  await heading(page, "Opening with Face ID");
  await button(page, "Cancel").click();
  await heading(page, "Face ID didn’t finish");
  assert(await button(page, setupChoice).isVisible());
  if (snap) await snap("01b-no-passkey-or-cancelled-open");
  await presence(true);
}

async function walkChromium(browser, viewport, theme) {
  await control("reset");
  const { context, page, presence, session, authenticatorId } = await newPasskeyContext(browser, viewport, theme);
  const snap = (state) => capture(page, "chromium", viewport, theme, state);
  const responses = [];
  page.on("response", (response) => {
    const url = new URL(response.url());
    responses.push(response.status() + " " + response.request().method() + " " + url.pathname);
    if (responses.length > 8) responses.shift();
  });
  try {
    const errors = [];
    const signals = [];
    await context.exposeFunction("recordSignal", (method, details) => signals.push({ method, details }));
    await context.addInitScript(() => {
      PublicKeyCredential.signalAllAcceptedCredentials = (details) => {
        window.recordSignal("accepted", details);
        return Promise.reject(new Error("synthetic unavailable signal"));
      };
      PublicKeyCredential.signalUnknownCredential = (details) => {
        window.recordSignal("unknown", details);
        throw new Error("synthetic unavailable signal");
      };
    });
    page.on("pageerror", (err) => errors.push(err.message));
    await visit(page, "open");
    await heading(page, "Open your request");
    assert.equal(await page.getByRole("button").count(), 2);
    assert.deepEqual(signals, []);
    assert.equal((await counts("open", 0, 0)).reads, 0);
    assert(!await page.getByText(fixture.cases.open.Title, { exact: true }).isVisible());

    await page.keyboard.press("Tab");
    await page.keyboard.press("Tab");
    assert(await button(page, "Open with Face ID").evaluate((element) =>
      element.matches(":focus-visible") && getComputedStyle(element).outlineStyle !== "none"));
    await snap("01-cold-link");
    await withoutPasskey(page, presence, snap);
    await enroll(page, "open", snap);
    await snap("03-setup-finished");
    await counts("open", 0, 1);
    const { credentials } = await session.send("WebAuthn.getCredentials", { authenticatorId });
    assert.equal(credentials.length, 1, "exactly one discoverable credential");
    assert(credentials[0].isResidentCredential);
    const asURLBase64 = (value) => Buffer.from(value, "base64").toString("base64url");
    const accepted = { method: "accepted", details: {
      rpId: fixture.rpId, userId: asURLBase64(credentials[0].userHandle),
      allAcceptedCredentialIds: [asURLBase64(credentials[0].credentialId)],
    } };
    assert.deepEqual(signals, [accepted]);
    const verified = await automaticOpen(browser, viewport, theme, credentials[0]);
    // Carry the virtual platform authenticator's incremented counter back
    // into the primary test context before that context uses the key again.
    await session.send("WebAuthn.removeCredential", { authenticatorId, credentialId: credentials[0].credentialId });
    await session.send("WebAuthn.addCredential", { authenticatorId, credential: verified });

    await visit(page, "open");
    await onRequest(page, "open");
    await snap("04-warm-link");
    await context.clearCookies({ name: fixture.sessionCookie });
    await visit(page, "open");
    await heading(page, "Open your request");
    await button(page, "Open with Face ID").click();
    await onRequest(page, "open");
    await snap("05-cold-return");
    assert.deepEqual(signals, [accepted, accepted]);
    await counts("open", 0, 1);

    await visit(page, "approve");
    await onRequest(page, "approve");
    await presence(false);
    await button(page, "Approve").click();
    await heading(page, "Approve with Face ID");
    assert(await page.locator(".approval-facts").getByText("Sample files", { exact: true }).isVisible());
    await snap("06-approve-face-id");
    await button(page, "Cancel").click();
    await heading(page, "Face ID didn’t finish");
    await counts("approve", 0);
    await presence(true);
    await button(page, "Approve").click();
    await expectReceipt(page, approveReceipt);
    await snap("07-approved");
    await counts("approve", 1);

    await link(page, "Open requests").click();
    await heading(page, "Open requests");
    await snap("08-open-requests");
    await page.goBack();
    await heading(page, "Already answered");
    assert.equal(await button(page, "Approve").count(), 0);
    await snap("09-back-after-answer");
    await counts("approve", 1);

    await visit(page, "deny");
    await presence(false);
    await button(page, "Deny").click();
    await expectReceipt(page, denyReceipt);
    await snap("10-denied");
    await counts("deny", 1);
    await presence(true);

    await visit(page, "cancel");
    await presence(false);
    await button(page, "Approve").click();
    await heading(page, "Approve with Face ID");
    await button(page, "Cancel").click();
    await heading(page, "Face ID didn’t finish");
    await snap("11-cancelled-approval");
    await counts("cancel", 0);
    await presence(true);

    await visit(page, "answered");
    await control("answered", { case: "answered" });
    await button(page, "Approve").click();
    await heading(page, "Already answered");
    await snap("12-answered-elsewhere");
    await counts("answered", 0);

    await visit(page, "change");
    await control("changed", { case: "change" });
    await button(page, "Approve").click();
    await heading(page, "Request changed");
    await snap("13-changed");
    await counts("change", 0);
    await link(page, "Open the request again").click();
    assert(await page.getByText("A different sample folder", { exact: true }).isVisible());

    await control("outage", { on: "1" });
    const before = await counts("open", 0);
    await visit(page, "open");
    await heading(page, "Can’t open this request");
    assert(!await page.getByText(fixture.cases.open.Title, { exact: true }).isVisible());
    await snap("14-authentik-down");
    assert.equal((await counts("open", 0)).reads, before.reads);
    await control("outage", { on: "0" });

    await visit(page, "lost");
    const lostPath = fixture.origin + fixture.cases.lost.Path + "/answer";
    await page.route(lostPath, async (route) => {
      const response = await route.fetch({ maxRetries: 0 });
      assert.equal(response.status(), 200);
      await route.abort("connectionreset");
    }, { times: 1 });
    await button(page, "Deny").click();
    await heading(page, "Answer not confirmed");
    await snap("15-lost-reply");
    assert.equal(await button(page, "Approve").count(), 0);
    assert.equal(await button(page, "Deny").count(), 0);
    await counts("lost", 1);
    await button(page, "Send Deny again").click({ timeout: 15000 });
    await expectReceipt(page, denyReceipt);
    await snap("16-lost-reply-retry-receipt");
    await counts("lost", 1);

    await control("fail-write", { case: "retry" });
    await visit(page, "retry");
    await button(page, "Approve").click();
    await heading(page, "Answer not confirmed");
    await snap("17-unconfirmed-approve");
    await counts("retry", 1);
    await page.reload();
    await heading(page, "Answer not confirmed");
    const retryStatus = page.getByRole("heading", { name: "Answer not confirmed", exact: true });
    assert(await retryStatus.evaluate((el) => el.getBoundingClientRect().bottom <= window.innerHeight));
    assert(await button(page, "Send Approve again").evaluate((el) => el.getBoundingClientRect().bottom <= window.innerHeight));
    assert.equal(await button(page, "Deny").count(), 0);
    assert.equal(await button(page, "Send Deny again").count(), 0);
    await snap("17b-unconfirmed-after-reload");
    await button(page, "Send Approve again").click({ timeout: 15000 });
    await expectReceipt(page, approveReceipt);
    await snap("18-approve-retry-receipt");
    await counts("retry", 2);

    await visit(page, "double");
    let requests = 0;
    const answerPath = fixture.origin + fixture.cases.double.Path + "/answer";
    await page.route(answerPath, async (route) => {
      requests++;
      await route.continue();
    });
    const dispatched = await button(page, "Deny").evaluate((element) => {
      const fetch = window.fetch;
      let dispatches = 0;
      window.fetch = (url, options) => {
        if (url === element.form.getAttribute("action") && options.method === "POST") dispatches++;
        return fetch(url, options);
      };
      try {
        element.click();
        // This submit was queued before the first click disabled the button.
        element.form.dispatchEvent(new SubmitEvent("submit", {
          bubbles: true, cancelable: true, submitter: element,
        }));
      } finally {
        window.fetch = fetch;
      }
      return dispatches;
    });
    assert.equal(dispatched, 1, "double tap dispatched a second answer POST");
    await expectReceipt(page, denyReceipt);
    await page.unroute(answerPath);
    assert.equal(requests, 1, "double tap sent a second answer POST");
    await snap("19-double-tap-receipt");
    await counts("double", 1);

    await visit(page, "withdrawn");
    await heading(page, "Request withdrawn");
    await snap("20-withdrawn");
    await counts("withdrawn", 0);
    await visit(page, "expired");
    await heading(page, "Request expired");
    await snap("21-expired");
    await counts("expired", 0);
    await page.goto(syntheticMissing);
    await heading(page, "Request not found");
    await snap("22-not-found");

    await visit(page, "open");
    await context.setOffline(true);
    await heading(page, "You’re offline");
    await snap("23-offline");
    await counts("open", 0);
    await context.setOffline(false);

    const noScript = await browser.newContext({
      ...browserOptions(viewport, theme), javaScriptEnabled: false, storageState: await context.storageState(),
    });
    assertPrivateContext(noScript);
    try {
      const plain = await noScript.newPage();
      await visit(plain, "long");
      await onRequest(plain, "long");
      assert(!await plain.getByText("Read the full question", { exact: true }).isVisible());
      assert(await plain.locator("#phone-title").evaluate((title) => title.scrollHeight <= title.clientHeight + 1));
      await visit(plain, "no-script");
      await onRequest(plain, "no-script");
      assert(await button(plain, "Approve").isDisabled());
      const explanation = plain.locator("footer noscript p");
      assert(await explanation.isVisible());
      assert.equal(await explanation.textContent(), "Approve needs JavaScript to use Face ID. You can still choose Deny.");
      await capture(plain, "chromium", viewport, theme, "24-without-script");
      await button(plain, "Deny").click();
      await expectReceipt(plain, denyReceipt);
      await capture(plain, "chromium", viewport, theme, "25-without-script-receipt");
      await counts("no-script", 1);
    } finally {
      await noScript.close();
    }

    await control("past-30-days");
    await visit(page, "open");
    await heading(page, "Open your request");
    await button(page, "Open with Face ID").click();
    await heading(page, "This phone can’t open requests");
    assert(await button(page, "Sign in again").isVisible());
    assert(!await button(page, "Open with Face ID").isVisible());
    await snap("26-setup-ended");
    await counts("open", 0, 1);
    await enroll(page, "open", snap, { signIn: "Sign in again", shot: "27-setup-after-30-days" });
    await snap("28-setup-after-30-days-return");
    // Keep the expired key through enrollment. Afterward, select the new one
    // for the removed-phone case by taking only the expired key out of CDP.
    await session.send("WebAuthn.removeCredential", { authenticatorId, credentialId: credentials[0].credentialId });
    await counts("open", 0, 2);

    await page.goto(fixture.origin + fixture.list);
    await link(page, "This phone").click();
    await heading(page, "This phone");
    assert(await page.getByText("Set up", { exact: true }).isVisible());
    assert.match(await page.locator(".device-list").textContent(), /in 29 days/);
    assert(await page.getByText("Ends", { exact: true }).isVisible());
    assert(await page.getByText(deviceListNote, { exact: true }).isVisible());
    await snap("05-phone-list");
    await control("outage", { on: "1" });
    await removeCurrent(page).click();
    await heading(page, "Removal isn’t finished yet");
    assert.match(await page.locator("#feedback-text").textContent(), /Removal will finish on its own\. You can close this page\./);
    assert(await link(page, "Open Authentik").isVisible());
    await snap("30-removal-pending");
    await page.route(fixture.origin + "/phone/remove", async (route) => {
      await route.fulfill({ status: 503, json: { state: "removal-unproven" } });
    }, { times: 1 });
    await button(page, /^Check removal again set up /).click();
    await heading(page, "End this phone’s access in Authentik");
    await snap("31-removal-unproven");
    await control("outage", { on: "0" });
    await button(page, /^Check removal again set up /).click();
    await heading(page, "Phone removed");
    await snap("32-removed");
    await context.clearCookies({ name: fixture.sessionCookie });
    await visit(page, "open");
    await button(page, "Open with Face ID").click();
    await heading(page, "This phone can’t open requests");
    assert(await button(page, "Sign in again").isVisible());
    assert(!await button(page, "Open with Face ID").isVisible());
    assert(!await page.getByText("Use Face ID to see the request.", { exact: true }).isVisible());
    const removedCredential = (await session.send("WebAuthn.getCredentials", { authenticatorId })).credentials[0];
    assert.deepEqual(signals.at(-1), { method: "unknown", details: {
      rpId: fixture.rpId, credentialId: asURLBase64(removedCredential.credentialId),
    } });
    await snap("33-removed-phone-refused");
    await counts("open", 0, 2);

    await control(theme === "light" ? "fail-exchange" : "refuse-authorization");
    await button(page, "Sign in again").click();
    await heading(page, "Couldn’t finish sign-in");
    const notice = await page.locator(".notice").first().textContent();
    if (theme === "light") {
      assert.match(notice, /^Check your connection\./);
    } else {
      assert.equal(notice, "Sign-in didn't finish. Open the request link again and sign in.");
    }
    assert.equal(await link(page, "Try again").getAttribute("href"), fixture.cases.open.Path);
    await snap("34-sign-in-unavailable");
    await link(page, "Try again").click();
    await heading(page, "Open your request");
    assert.equal(page.url(), fixture.origin + fixture.cases.open.Path);
    await counts("open", 0, 3);

    await page.goto(fixture.origin + fixture.settings);
    await heading(page, "Open your phone list");
    const phoneInstruction = page.getByText("Use Face ID to see your phones.", { exact: true });
    assert(await phoneInstruction.isVisible());
    await button(page, "Open with Face ID").click();
    await heading(page, "This phone can’t open requests");
    assert(!await phoneInstruction.isVisible());
    await snap("64-removed-phone-refused-in-settings");

    assert.equal((await counts("open", 0, 3)).totalWrites, 7);
    assert.deepEqual(errors, []);
    const store = await page.evaluate(async () => ({
      local: localStorage.length, session: sessionStorage.length,
      registrations: (await navigator.serviceWorker.getRegistrations()).length,
    }));
    assert.deepEqual(store, { local: 0, session: 0, registrations: 0 });
    console.log("Chromium virtual passkey", viewport, theme, "operator write counts verified");
  } catch (error) {
    const state = await page.locator("#feedback-title").textContent({ timeout: 500 }).catch(() => "");
    console.error("Last browser state:", state, responses);
    throw error;
  } finally {
    await context.close();
  }
}


async function heldScript(page, snap) {
  const gate = Promise.withResolvers();
  await page.route("**/phone/app.js", async (route) => {
    await Promise.all([gate.promise, new Promise((resolve) => setTimeout(resolve, 3000))]);
    await route.continue();
  }, { times: 1 });
  const geometry = () => page.evaluate(() => [".approval-facts", "#phone-title", "#approve", "#deny"].map((selector) => {
    const { x, y, width, height } = document.querySelector(selector).getBoundingClientRect();
    return { x, y, width, height };
  }));
  const href = fixture.origin + fixture.cases.shift.Path;
  await page.goto(href, { waitUntil: "commit" });
  await button(page, "Getting ready").waitFor();
  assert(await button(page, "Getting ready").isDisabled());
  assert(await button(page, "Deny").isEnabled());
  assert.equal(await page.locator("#activity[aria-live=polite]").count(), 1);
  const before = await geometry();
  try {
    await snap("35-script-held");
  } finally {
    gate.resolve();
  }
  await button(page, "Approve").waitFor();
  assert(await button(page, "Approve").isEnabled());
  const after = await geometry();
  assert.deepEqual(after, before, "the script moved content or decision buttons");
  const [, , approve, deny] = before;
  assert.equal(approve.width, deny.width);
  assert.equal(approve.height, deny.height);
  await snap("36-script-ready");
  await page.touchscreen.tap(deny.x + deny.width / 4, deny.y + deny.height / 2);
  await expectReceipt(page, denyReceipt);
  await snap("37-tap-at-original-deny-position");
  await counts("shift", 1);
}

async function signInWithSecondNotification(f, altSnap) {
  const { context, page } = f;
  const other = await newPasskeyPage(context);
  const held = Promise.withResolvers();
  const release = Promise.withResolvers();
  await page.route("**/application/o/authorize/?*", async (route) => {
    held.resolve();
    await release.promise;
    await route.continue();
  }, { times: 1 });
  try {
    await button(page, setupChoice).click();
    await held.promise;
    await visit(other.page, "pending-link");
    await heading(other.page, "Open your request");
    await other.presence(false);
    const begun = other.page.waitForResponse((response) => response.url().endsWith("/phone/open/begin"));
    await button(other.page, "Open with Face ID").click();
    assert((await begun).ok());
    await button(other.page, "Cancel").click();
    await heading(other.page, "Face ID didn’t finish");
    release.resolve();
    await page.bringToFront();
    await heading(page, "Set up this phone");
    await button(page, "Use Face ID on this phone").click();
    await onRequest(page, "open");
    await altSnap(page, "59-first-tab-after-sign-in");
    await visit(other.page, "pending-link");
    await onRequest(other.page, "pending-link");
    await altSnap(other.page, "60-second-tab-own-request");
    await counts("open", 0, 1);
    await counts("pending-link", 0, 1);
  } finally {
    release.resolve();
    await other.page.close();
  }
}

async function openInTwoTabs(f, snap) {
  const { context, page, session, authenticatorId } = f;
  const { credentials } = await session.send("WebAuthn.getCredentials", { authenticatorId });
  const other = await newPasskeyPage(context);
  const held = Promise.withResolvers();
  const release = Promise.withResolvers();
  try {
    await other.session.send("WebAuthn.addCredential", { authenticatorId: other.authenticatorId, credential: credentials[0] });
    await context.clearCookies({ name: fixture.sessionCookie });
    await visit(page, "open");
    await visit(other.page, "open");
    await page.route("**/phone/open/begin", async (route) => {
      const response = await route.fetch();
      held.resolve();
      await release.promise;
      await route.fulfill({ response });
    }, { times: 1 });
    await page.bringToFront();
    await button(page, "Open with Face ID").click();
    await held.promise;
    await other.page.bringToFront();
    await button(other.page, "Open with Face ID").click();
    await onRequest(other.page, "open");
    // Both virtual authenticators represent the same installed passkey.
    // Give the held tab the counter the other tab just advanced.
    const updated = await other.session.send("WebAuthn.getCredentials", { authenticatorId: other.authenticatorId });
    await session.send("WebAuthn.removeCredential", { authenticatorId, credentialId: credentials[0].credentialId });
    await session.send("WebAuthn.addCredential", { authenticatorId, credential: updated.credentials[0] });
    await page.bringToFront();
    release.resolve();
    await onRequest(page, "open");
    await snap("38-two-tabs-recovered");
    await counts("open", 0, 1);
  } finally {
    release.resolve();
    await other.page.close();
  }
}

async function staleOpening(f, snap) {
  const { context, page } = f;
  for (const refusals of [1, 2]) {
    await context.clearCookies({ name: fixture.sessionCookie });
    await visit(page, "open");
    const denied = [];
    await page.route("**/phone/open/finish", async (route) => {
      await control("advance-clock", { past: "challenge" });
      let response;
      try {
        response = await route.fetch();
        denied.push([response.status(), (await response.json()).state]);
      } finally {
        await control("advance-clock");
      }
      await route.fulfill({ response });
    }, { times: refusals });
    await button(page, "Open with Face ID").click();
    if (refusals === 1) {
      await onRequest(page, "open");
      await snap("39-stale-challenge-recovered");
    } else {
      await heading(page, "Try Face ID again");
      assert(await button(page, "Open with Face ID").isVisible());
      assert(!await button(page, "Sign in again").isVisible());
      await snap("40-stale-challenge-needs-tap");
    }
    assert.deepEqual(denied, Array.from({ length: refusals }, () => [403, "try-again"]));
  }
  await button(page, "Open with Face ID").click();
  await onRequest(page, "open");
  await counts("open", 0, 1);
}

async function cancelOpeningFetch(f, snap) {
  const { context, page } = f;
  await context.clearCookies({ name: fixture.sessionCookie });
  await visit(page, "open");
  const seen = Promise.withResolvers();
  const release = Promise.withResolvers();
  await page.route("**/phone/open/begin", async (route) => {
    seen.resolve();
    await release.promise;
    await route.abort().catch(() => {});
  }, { times: 1 });
  try {
    await button(page, "Open with Face ID").click();
    await seen.promise;
    const failed = page.waitForEvent("requestfailed", (request) => request.url().endsWith("/phone/open/begin"));
    await button(page, "Cancel").click();
    await heading(page, "Face ID didn’t finish");
    assert.match((await failed).failure().errorText, /ERR_ABORTED/);
    await snap("41-cancel-during-open-fetch");
  } finally {
    release.resolve();
  }
  await button(page, "Open with Face ID").click();
  await onRequest(page, "open");
  await counts("open", 0, 1);
}

async function longQuestion(f, snap) {
  const { page, presence } = f;
  await visit(page, "open");
  await onRequest(page, "open");
  assert(!await page.getByText("Read the full question", { exact: true }).isVisible());
  assert(await page.getByText("If you say no", { exact: true }).isVisible());
  assert(await page.getByText("The request is recorded as denied.", { exact: true }).isVisible());
  await snap("63-short-question-and-deny-consequence");
  await visit(page, "long");
  await onRequest(page, "long");
  assert.equal(fixture.cases.long.Title.length, 1000);
  const facts = () => page.evaluate(() => {
    const facts = document.querySelector(".approval-facts");
    const question = document.querySelector(".question-preview");
    const rect = facts.getBoundingClientRect();
    const questionRect = question.getBoundingClientRect();
    return {
      labels: Array.from(facts.querySelectorAll("dt"), (label) => label.textContent),
      factsFit: rect.top >= 0 && rect.bottom <= document.querySelector("main").getBoundingClientRect().bottom,
      questionBelow: questionRect.top >= rect.bottom,
      clamped: questionRect.height <= 2 * parseFloat(getComputedStyle(question).lineHeight) + 1,
      clipped: question.scrollHeight > question.clientHeight,
    };
  });
  const wanted = { labels: ["Target", "Allows", "Valid until"], factsFit: true, questionBelow: true, clamped: true, clipped: true };
  assert.deepEqual(await facts(), wanted);
  await snap("42-long-question-request");
  await page.getByText("Read the full question", { exact: true }).click();
  assert.equal(await page.locator("#question-detail p").textContent(), fixture.cases.long.Title);
  await snap("43-full-question-expanded");
  await presence(false);
  await button(page, "Approve").click();
  await heading(page, "Approve with Face ID");
  assert.deepEqual(await facts(), wanted);
  await snap("44-long-question-face-id");
  await button(page, "Cancel").click();
  await heading(page, "Face ID didn’t finish");
  await presence(true);
  await counts("long", 0);

  await visit(page, "long");
  await page.evaluate(() => { document.documentElement.style.fontSize = "200%"; });
  assert.equal(await page.locator("html").evaluate((html) => getComputedStyle(html).fontSize), "32px");
  await snap("45-request-200-percent-text");
  await page.locator("#approve").focus();
  await page.locator("#deny").focus();
  assert(await page.locator("#deny").evaluate((el) => {
    const rect = el.getBoundingClientRect();
    return rect.top >= 0 && rect.bottom <= innerHeight && document.activeElement === el;
  }), "Deny must be reachable at 200 percent text");
  await snap("46-answer-controls-200-percent-text");
  await page.goto(fixture.origin + fixture.list);
  await page.evaluate(() => { document.documentElement.style.fontSize = "200%"; });
  await snap("47-list-200-percent-text");
}

async function denyWhileApprovalPending(f, snap, altSnap) {
  const { page, context } = f;
  const oldTab = await context.newPage();
  try {
    await visit(oldTab, "stale-deny");
    await onRequest(oldTab, "stale-deny");
    await visit(page, "stale-deny");
    await control("fail-write", { case: "stale-deny" });
    await button(page, "Approve").click();
    await heading(page, "Answer not confirmed");
    await snap("48-earlier-approve-unconfirmed");
    await button(oldTab, "Deny").click();
    await heading(oldTab, "Couldn’t send Deny");
    assert.equal(await oldTab.locator("#feedback-text").textContent(),
      "Deny can't be sent now. Open the request again to see the result.");
    await altSnap(oldTab, "49-stale-tab-deny-refused");
    await link(oldTab, "Open the request again").click();
    await heading(oldTab, "Answer not confirmed");
    assert(await button(oldTab, "Send Approve again").isVisible());
    assert(!await button(oldTab, "Deny").isVisible());
    await altSnap(oldTab, "50-only-the-earlier-approve-can-retry");
    await counts("stale-deny", 1);
  } finally {
    await oldTab.close();
  }
}

async function readLimit(page, snap) {
  const url = fixture.origin + fixture.cases.limited.Path;
  await control("freeze-read-window", { on: "1" });
  try {
    // Exhaust the disposable session's actual shared read budget.
    const status = await page.evaluate((url) => Promise.all(Array.from({ length: 5 }, () =>
      fetch(url, { headers: { Accept: "application/json" }, cache: "no-store" }).then((response) => response.status))), url);
    assert(status.includes(429));
    await page.goto(url);
    await heading(page, "Wait a few seconds");
    assert.match(await page.locator("#activity").textContent(), /Wait a few seconds/);
    await snap("51-read-limited");
    await counts("limited", 0);
  } finally {
    await control("freeze-read-window");
  }
}

async function managePhones(browser, f, viewport, theme, altSnap) {
  const { page, context, session, authenticatorId } = f;
  await context.clearCookies({ name: fixture.sessionCookie });
  await visit(page, "open");
  await page.evaluate(() => { document.documentElement.style.fontSize = "200%"; });
  await altSnap(page, "58-unlock-200-percent-text");
  await page.evaluate(() => { document.documentElement.style.removeProperty("font-size"); });
  const { credentials } = await session.send("WebAuthn.getCredentials", { authenticatorId });
  await button(page, setupChoice).click();
  await heading(page, "Set up this phone");
  const began = page.waitForResponse((response) => response.url().endsWith("/phone/setup/begin"));
  await button(page, "Use Face ID on this phone").click();
  const options = (await (await began).json()).options.publicKey;
  assert.deepEqual(options.excludeCredentials.map((credential) => credential.id),
    [Buffer.from(credentials[0].credentialId, "base64").toString("base64url")]);
  await heading(page, "This phone is already set up");
  await altSnap(page, "52-existing-passkey-excluded");
  assert.equal((await session.send("WebAuthn.getCredentials", { authenticatorId })).credentials.length, 1);
  await button(page, "Open with Face ID").click();
  await onRequest(page, "open");
  await counts("open", 0, 2);

  await control("seed-two-phones");
  await page.goto(fixture.origin + fixture.settings);
  await heading(page, "This phone");
  assert.equal(await page.locator(".device-list li").count(), 3);
  assert.deepEqual((await page.locator(".device-label").allTextContents()).sort(), ["Phone", "Phone", "iPhone, Safari"]);
  assert.equal(await removeCurrent(page).count(), 1);
  const dates = (page) => page.locator(".device-list time").evaluateAll((times) => times.map((time) => time.dateTime));
  const listedDates = await dates(page);
  await altSnap(page, "53-this-phone-three-devices");
  const fourth = await newPasskeyContext(browser, viewport, theme);
  const next = fourth.page;
  try {
    await visit(next, "open");
    await button(next, setupChoice).click();
    await heading(next, "Three phones are already set up");
    assert.equal(await next.getByText("Set up", { exact: true }).count(), 3);
    const remove = button(next, /^Remove set up \d{1,2} [A-Z][a-z]{2} \d{4}$/);
    assert.equal(await remove.count(), 3);
    for (const card of await next.locator(".device-list li").all()) {
      const date = (await card.locator("time").first().textContent()).split(",")[0];
      assert.equal(await card.getByRole("button", { name: "Remove set up " + date, exact: true }).count(), 1);
    }
    assert.deepEqual((await next.locator(".device-label").allTextContents()).sort(), ["Phone", "Phone", "iPhone, Safari"]);
    assert.equal(await button(next, "Use Face ID on this phone").count(), 0);
    assert.deepEqual(await dates(next), listedDates);
    await altSnap(next, "54-fourth-phone-cap");
    const removal = next.waitForResponse((response) => response.url().endsWith("/phone/remove"));
    await remove.first().click();
    assert.deepEqual(await (await removal).json(), { state: "removed" });
    await heading(next, "Phone removed");
    await altSnap(next, "55-device-removed-in-setup");
    await button(next, "Continue setup").click();
    await heading(next, "Set up this phone");
    assert.equal(await next.locator(".device-list li").count(), 2);
    await button(next, "Use Face ID on this phone").click();
    await onRequest(next, "open");
    await altSnap(next, "56-fourth-phone-after-freeing-slot");
    await counts("open", 0, 3);

    await next.goto(fixture.origin + fixture.settings);
    await heading(next, "This phone");
    assert.equal(await next.locator(".device-list li").count(), 3);
    await next.route("**/phone/remove", async (route) => {
      await control("advance-clock", { past: "session" });
      let response;
      try {
        response = await route.fetch();
        assert.equal(response.status(), 403);
      } finally {
        await control("advance-clock");
      }
      await route.fulfill({ response });
    }, { times: 1 });
    await removeCurrent(next).click();
    await heading(next, "Face ID is needed again");
    assert.equal(await next.locator("#feedback-text").textContent(), "Use Face ID again, then remove it.");
    await altSnap(next, "57-unlock-again-for-removal");
    const opened = next.waitForResponse((response) => response.url().endsWith("/phone/open/finish") && response.ok());
    const reloaded = next.waitForEvent("framenavigated", (frame) => frame === next.mainFrame());
    await button(next, "Open with Face ID").click();
    await opened;
    await reloaded;
    await heading(next, "This phone");
    assert(await removeCurrent(next).isVisible());
  } finally {
    await fourth.context.close();
  }
}

async function busyLoginCallback(browser, viewport, theme, altSnap) {
  const { context, page } = await newPasskeyContext(browser, viewport, theme);
  let held = false;
  try {
    // Signal API support is optional, even when WebAuthn itself is available.
    await context.addInitScript(() => {
      PublicKeyCredential.signalAllAcceptedCredentials = undefined;
      PublicKeyCredential.signalUnknownCredential = undefined;
    });
    await visit(page, "pending-link");
    await heading(page, "Open your request");
    const before = await counts("pending-link", 0);
    await control("login-exchanges", { hold: "1" });
    held = true;
    const callback = (response) => new URL(response.url()).pathname === "/auth/callback";
    const seen = [];
    page.on("response", (response) => { if (callback(response)) seen.push(response.status()); });
    const first = page.waitForResponse(callback);
    await button(page, setupChoice).click();
    const limited = await first;
    assert.equal(limited.status(), 429);
    assert.equal(limited.headers()["referrer-policy"], "no-referrer");
    assert.equal(limited.headers()["retry-after"], "3");
    await page.getByText("Trying again in three seconds.", { exact: true }).waitFor();
    await altSnap(page, "61-callback-automatic-retry");
    const second = await page.waitForResponse(callback);
    assert.equal(second.status(), 429);
    assert(second.url() === limited.url(), "automatic retry must reuse the exact callback");
    assert(second.request().timing().startTime - limited.request().timing().startTime >= 3000);
    await link(page, "Try again").waitFor();
    await altSnap(page, "62-callback-tap-to-retry");
    await page.waitForTimeout(3200);
    assert.deepEqual(seen, [429, 429], "callback must stop retrying until tapped");
    await control("login-exchanges");
    held = false;
    await link(page, "Try again").click();
    await heading(page, "Set up this phone");
    await button(page, "Use Face ID on this phone").click();
    await onRequest(page, "pending-link");
    assert.deepEqual(seen, [429, 429, 303]);
    assert.equal((await counts("pending-link", 0, before.logins + 1)).totalWrites, before.totalWrites);
  } finally {
    if (held) await control("login-exchanges");
    await context.close();
  }
}

async function refusedPhoneNotice(browser, viewport, theme) {
  for (const [status, message] of [
    [503, "Couldn't set up this phone. Nothing was added. Try again later."],
    [429, "Too many phones were set up today. Try again tomorrow."],
  ]) {
    await control("reset");
    const { context, page } = await newPasskeyContext(browser, viewport, theme);
    try {
      await visit(page, "open");
      await button(page, setupChoice).click();
      await heading(page, "Set up this phone");
      await control("phone-notice-status", { status });
      await button(page, "Use Face ID on this phone").click();
      await heading(page, "Setup couldn’t finish");
      assert(await page.getByText(message, { exact: true }).isVisible());
      assert(!(await context.cookies()).some(cookie => cookie.name === fixture.sessionCookie));
    } finally {
      await context.close();
    }
  }
}

async function walkRegressions(browser, viewport, theme) {
  await control("reset");
  const f = await newPasskeyContext(browser, viewport, theme);
  const { context, page } = f;
  const altSnap = (target, state) => capture(target, "chromium", viewport, theme, state);
  const snap = (state) => altSnap(page, state);
  const errors = [];
  context.on("weberror", (error) => errors.push(error.error().message));
  try {
    // The first visit has no key, yet setup is available before trying Face ID.
    await visit(page, "open");
    assert(await button(page, "Open with Face ID").isVisible());
    assert(await button(page, setupChoice).isVisible());
    await counts("open", 0, 0);
    await signInWithSecondNotification(f, altSnap);
    await heldScript(page, snap);
    await openInTwoTabs(f, snap);
    await staleOpening(f, snap);
    await cancelOpeningFetch(f, snap);
    await longQuestion(f, snap);
    await denyWhileApprovalPending(f, snap, altSnap);
    await readLimit(page, snap);
    await managePhones(browser, f, viewport, theme, altSnap);
    assert.equal((await counts("open", 0, 3)).totalWrites, 2);
    await control("reset");
    await busyLoginCallback(browser, viewport, theme, altSnap);
    assert.deepEqual(errors, []);
    console.log("Chromium page regressions", viewport, theme, "operator write counts verified");
  } finally {
    await context.close();
  }
}

async function automaticOpen(browser, viewport, theme, credential) {
  const { context, page, session, authenticatorId } = await newPasskeyContext(browser, viewport, theme, false);
  try {
    await session.send("WebAuthn.addCredential", { authenticatorId, credential });
    await visit(page, "open");
    await onRequest(page, "open");
    await counts("open", 0, 1);
    await capture(page, "chromium", viewport, theme, "03b-automatic-return");
    const { credentials } = await session.send("WebAuthn.getCredentials", { authenticatorId });
    return credentials[0];
  } finally {
    await context.close();
  }
}

async function layoutWebKit(browser, viewport, theme) {
  await control("reset");
  const context = await browser.newContext(browserOptions(viewport, theme));
  assertPrivateContext(context);
  const page = await context.newPage();
  page.setDefaultTimeout(8000);
  try {
    await visit(page, "open");
    await heading(page, "Open your request");
    await capture(page, "webkit", viewport, theme, "01-cold-link-layout");
    assert.equal((await counts("open", 0, 0)).reads, 0);
    await page.goto(fixture.origin + "/phone/setup");
    await heading(page, "Setup timed out");
    await capture(page, "webkit", viewport, theme, "02-setup-ended-layout");
    await visit(page, "open");
    await button(page, setupChoice).click();
    await heading(page, "Set up this phone");
    assert(await page.getByText(setupNote, { exact: true }).isVisible());
    await capture(page, "webkit", viewport, theme, "02-first-setup");
    const seeded = await control("layout-session");
    await context.addCookies([{
      name: fixture.sessionCookie, value: seeded.session, url: fixture.origin,
      httpOnly: true, secure: true, sameSite: "Lax",
    }, {
      name: "__Host-approval-setup-finished", value: fixture.cases.open.Path, url: fixture.origin,
      httpOnly: true, secure: true, sameSite: "Lax",
    }]);
    await visit(page, "open");
    await onRequest(page, "open");
    assert(!await page.getByText("Read the full question", { exact: true }).isVisible());
    assert(await page.getByText(setupFinished, { exact: true }).isVisible());
    await capture(page, "webkit", viewport, theme, "03-setup-finished");
    await page.goto(fixture.origin + fixture.list);
    await heading(page, "Open requests");
    await capture(page, "webkit", viewport, theme, "04-list-layout");
    await link(page, "This phone").click();
    await heading(page, "This phone");
    assert(await page.getByText(deviceListNote, { exact: true }).isVisible());
    await capture(page, "webkit", viewport, theme, "05-phone-list");
    await visit(page, "long");
    await onRequest(page, "long");
    assert(await page.getByText("Read the full question", { exact: true }).isVisible());
    await capture(page, "webkit", viewport, theme, "06-full-question-available");
    assert.equal((await counts("open", 0, 1)).totalWrites, 0);
    console.log("WebKit layout only", viewport, theme);
  } finally {
    await context.close();
  }
}

async function main() {
  assert(["both", "chromium", "webkit"].includes(engine), "invalid browser selection");
  const proxy = { server: fixture.control };
  if (engine !== "webkit") {
    const browser = await playwright.chromium.launch({ executablePath: chrome, proxy });
    try {
      for (const viewport of viewports) {
        for (const theme of themes) {
          await walkChromium(browser, viewport, theme);
          if (viewport.width === 390) {
            await walkRegressions(browser, viewport, theme);
            if (theme === "light") await refusedPhoneNotice(browser, viewport, theme);
          }
        }
      }
    } finally {
      await browser.close();
    }
  }
  if (engine !== "chromium") {
    const browser = await playwright.webkit.launch({ proxy, executablePath: process.env.WEBKIT_PATH });
    try {
      for (const viewport of viewports) {
        for (const theme of themes) {
          await layoutWebKit(browser, viewport, theme);
        }
      }
    } finally {
      await browser.close();
    }
  }
}

main().catch((error) => {
  // Playwright errors and assertion diffs can contain private browser data.
  const location = String(error.stack).match(/phone_approval_browser\.cjs:\d+:\d+/)?.[0];
  console.error("Disposable phone browser proof failed", location || "before a test step");
  process.exitCode = 1;
});
