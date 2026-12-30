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
  await page.goto(fixture.origin + fixture.cases[name].Path);
}

async function heading(page, name) {
  await page.getByRole("heading", { name, exact: true }).waitFor({ timeout: 10000 });
}

async function onRequest(page, name) {
  await heading(page, fixture.cases[name].Title);
  assert.equal(page.url(), fixture.origin + fixture.cases[name].Path);
}

const button = (page, label) => page.getByRole("button", { name: label, exact: true });
const link = (page, label) => page.getByRole("link", { name: label, exact: true });

async function capture(page, browser, viewport, theme, state) {
  const target = path.join(output, browser, viewport.width + "x" + viewport.height, theme);
  fs.mkdirSync(target, { recursive: true });
  const layout = await page.evaluate(() => {
    const wide = Array.from(document.querySelectorAll(".viewport, .layout, main, .content, footer, .actions"))
      .some((element) => element.clientWidth > 0 && element.scrollWidth > element.clientWidth + 1);
    const short = Array.from(document.querySelectorAll("button, main a, summary"))
      .filter((element) => element.getClientRects().length && !element.closest("[hidden]"))
      .some((element) => element.getBoundingClientRect().height < 44);
    const scripts = Array.from(document.scripts, (script) => [script.getAttribute("src"), script.textContent.trim()]);
    return { wide, short, scripts };
  });
  assert(!layout.wide, state + " has horizontal overflow");
  assert(!layout.short, state + " has a control under 44px");
  assert.deepEqual(layout.scripts, [["/phone/app.js", ""]]);
  await page.screenshot({ path: path.join(target, state + ".png"), animations: "disabled" });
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
  const context = await browser.newContext(browserOptions(viewport, theme));
  assertPrivateContext(context);
  // Select the explicit unlock path deterministically. Automatic unlocking is
  // exercised separately with the virtual platform authenticator.
  if (manualOnly) {
    await context.addInitScript(() => {
      if (window.PublicKeyCredential) PublicKeyCredential.isUserVerifyingPlatformAuthenticatorAvailable = async () => false;
    });
  }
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
  await button(page, "Sign in to set up this phone").click();
  await heading(page, "Set up this phone");
  assert(await page.getByText("Anyone who adds a passkey can approve requests.").isVisible());
  assert(!await page.getByText(fixture.cases[name].Title, { exact: true }).isVisible());
  if (options.shot !== false) await snap(options.shot || "02-first-setup");
  await button(page, "Use Face ID on this phone").click();
  await onRequest(page, name);
}

async function withoutPasskey(page, presence, snap) {
  await presence(false);
  await button(page, "Open with Face ID").click();
  await heading(page, "Opening with Face ID");
  await button(page, "Cancel").click();
  await heading(page, "Face ID didn’t finish");
  assert(await page.getByText(/If this phone has no passkey/).isVisible());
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
    page.on("pageerror", (err) => errors.push(err.message));
    await visit(page, "open");
    await heading(page, "Open your request");
    assert.equal(await page.getByRole("button").count(), 1);
    assert.equal((await counts("open", 0, 0)).reads, 0);
    assert(!await page.getByText(fixture.cases.open.Title, { exact: true }).isVisible());

    await page.keyboard.press("Tab");
    await page.keyboard.press("Tab");
    assert(await button(page, "Open with Face ID").evaluate((element) =>
      element.matches(":focus-visible") && getComputedStyle(element).outlineStyle !== "none"));
    await snap("01-cold-link");
    await withoutPasskey(page, presence, snap);
    await enroll(page, "open", snap);
    await snap("03-setup-return");
    await counts("open", 0, 1);
    const { credentials } = await session.send("WebAuthn.getCredentials", { authenticatorId });
    assert.equal(credentials.length, 1, "exactly one discoverable credential");
    assert(credentials[0].isResidentCredential);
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
    await counts("open", 0, 1);

    await visit(page, "approve");
    await onRequest(page, "approve");
    await presence(false);
    await button(page, "Approve").click();
    await heading(page, "Approve with Face ID");
    assert(await page.locator("#feedback-text").getByText(/Sample files/).isVisible());
    await snap("06-approve-face-id");
    await button(page, "Cancel").click();
    await heading(page, "Face ID didn’t finish");
    await counts("approve", 0);
    await presence(true);
    await button(page, "Approve").click();
    await heading(page, "Approved");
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
    await heading(page, "Denied");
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
    await heading(page, "Denied");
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
    await heading(page, "Approved");
    await snap("18-approve-retry-receipt");
    await counts("retry", 2);

    await visit(page, "double");
    await button(page, "Deny").evaluate((element) => {
      element.click();
      element.click();
    });
    await heading(page, "Denied");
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
      await visit(plain, "no-script");
      await onRequest(plain, "no-script");
      assert.equal(await button(plain, "Approve").count(), 0);
      await capture(plain, "chromium", viewport, theme, "24-without-script");
      await button(plain, "Deny").click();
      await heading(plain, "Denied");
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
    await snap("26-setup-ended");
    await counts("open", 0, 1);
    await enroll(page, "open", snap, { shot: "27-setup-after-30-days" });
    await snap("28-setup-after-30-days-return");
    // Keep the expired key through enrollment. Afterward, select the new one
    // for the removed-phone case by taking only the expired key out of CDP.
    await session.send("WebAuthn.removeCredential", { authenticatorId, credentialId: credentials[0].credentialId });
    await counts("open", 0, 2);

    await page.goto(fixture.origin + fixture.list);
    await link(page, "This phone").click();
    await heading(page, "This phone");
    assert(await page.getByText("Set up", { exact: true }).isVisible());
    assert(await page.getByText("Ends", { exact: true }).isVisible());
    await snap("29-this-phone");
    await control("outage", { on: "1" });
    await button(page, "Remove this phone").click();
    await heading(page, "Removal isn’t finished yet");
    await snap("30-removal-pending");
    await page.route(fixture.origin + "/phone/remove", async (route) => {
      await route.fulfill({ status: 503, json: { state: "removal-unproven" } });
    }, { times: 1 });
    await button(page, "Check removal again").click();
    await heading(page, "End this phone’s access in Authentik");
    await snap("31-removal-unproven");
    await control("outage", { on: "0" });
    await button(page, "Check removal again").click();
    await heading(page, "Phone removed");
    await snap("32-removed");
    await context.clearCookies({ name: fixture.sessionCookie });
    await visit(page, "open");
    await button(page, "Open with Face ID").click();
    await heading(page, "This phone can’t open requests");
    await snap("33-removed-phone-refused");
    await counts("open", 0, 2);

    await control(theme === "light" ? "fail-exchange" : "refuse-authorization");
    await button(page, "Sign in to set up this phone").click();
    await heading(page, "Couldn’t finish sign-in");
    assert.equal(await link(page, "Try again").getAttribute("href"), fixture.cases.open.Path);
    await snap("34-sign-in-unavailable");
    await link(page, "Try again").click();
    await heading(page, "Open your request");
    assert.equal(page.url(), fixture.origin + fixture.cases.open.Path);
    await counts("open", 0, 3);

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
    await heading(page, "Setup has ended");
    await capture(page, "webkit", viewport, theme, "02-setup-ended-layout");
    const seeded = await control("layout-session");
    await context.addCookies([{
      name: fixture.sessionCookie, value: seeded.session, url: fixture.origin,
      httpOnly: true, secure: true, sameSite: "Lax",
    }]);
    await visit(page, "open");
    await onRequest(page, "open");
    await capture(page, "webkit", viewport, theme, "03-warm-request-layout");
    await page.goto(fixture.origin + fixture.list);
    await heading(page, "Open requests");
    await capture(page, "webkit", viewport, theme, "04-list-layout");
    await link(page, "This phone").click();
    await heading(page, "This phone");
    await capture(page, "webkit", viewport, theme, "05-this-phone-layout");
    await counts("open", 0, 0);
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
  console.error(error);
  process.exitCode = 1;
});
