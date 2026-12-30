import { execFile } from 'node:child_process';
import { randomBytes } from 'node:crypto';
import { chmodSync, mkdirSync, readFileSync, readdirSync, renameSync, symlinkSync, writeFileSync } from 'node:fs';
import { Agent, request as httpsRequest } from 'node:https';
import { isIPv4 } from 'node:net';
import { join } from 'node:path';
import { setTimeout as sleep } from 'node:timers/promises';
import { promisify } from 'node:util';
import { chromium } from 'playwright-core';
import {
  attempt, authorize, browserStep, enterPassword, issued, ProofFailure, requireProof as check, signedIn, withFixture,
} from './harness.mjs';

const exec = promisify(execFile);
const [scratch, project] = process.argv.slice(2);
const publicMode = process.env.WALK_MODE === 'public';
const appOrigin = publicMode ? 'https://approve.haynesnetwork.com' : 'https://app.approval.test:9443';
const identityOrigin = publicMode ? 'https://authentik.haynesnetwork.com' : 'https://identity.approval.test:9444';
const appHost = new URL(appOrigin).hostname;
const approvalSlug = publicMode ? 'dev-env-approvals' : 'approval';
const walkFiles = ['--file', 'compose.walk.yaml', ...(publicMode ? ['--file', 'compose.public.yaml'] : [])];
const approvalCookie = '__Host-approval-session';
const setupCookie = '__Host-approval-setup';
const callbackPath = '/auth/callback';
const identityCookie = 'authentik_session';
const asksPath = '/portal/projects/dev-env/environments/internal/asks';
const replicas = ['replica-a', 'replica-b'];
const setupButton = 'First time on this phone? Set it up';
const css = 'X-CSRF-Token';

async function docker(label, ...args) {
  try {
    return (await exec('docker', args, { timeout: 65_000 })).stdout.trim();
  } catch {
    throw new ProofFailure(`Docker operation failed: ${label}`);
  }
}

const composeArgs = ['compose', '--env-file', '/dev/null', '--file', 'compose.yaml', ...walkFiles, '--project-name', project];
const compose = (label, ...args) => docker(label, ...composeArgs, ...args);

async function bridgeAddress(service) {
  const id = await compose('locate ' + service, 'ps', '--quiet', service);
  const ip = await docker('address of ' + service, 'inspect',
    '--format', '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}', id);
  check(isIPv4(ip) && /^(10\.|172\.(1[6-9]|2[0-9]|3[01])\.|192\.168\.)/.test(ip),
    'fixture requested a non-private bridge address');
  return ip;
}

async function waitFor(label, ready, budget = 35_000, interval = 500) {
  const until = Date.now() + budget;
  do {
    if (await ready()) return;
    await sleep(interval);
  } while (Date.now() < until);
  throw new ProofFailure(`timed out waiting for ${label}`);
}

function writeOperatorToken() {
  const encode = obj => Buffer.from(JSON.stringify(obj)).toString('base64url');
  const token = [
    encode({ alg: 'none' }),
    encode({ aud: 'dev-env-operator', exp: Math.floor(Date.now() / 1000) + 3600 }),
    randomBytes(32).toString('base64url'),
  ].join('.');
  writeFileSync(join(scratch, 'wire/operator-token'), token, { mode: 0o600 });
  writeFileSync(join(scratch, 'runtime/operator-token'), token, { mode: 0o600 });
}

function writeRuntime(setup) {
  const identity = { subject: setup.subject, clientId: 'approval' };
  const config = publicMode ? identity : {
    ...identity, origin: appOrigin, issuer: identityOrigin + '/application/o/' + approvalSlug + '/',
    operatorOrigin: 'https://operator.approval.test:9445', databasePort: 5432,
  };
  const files = {
    'config.json': JSON.stringify(config),
    'oidc-secret': setup.clients.approval,
    'db-password': process.env.WALK_DB_PASSWORD,
    'phone-key': randomBytes(32).toString('base64'),
    'phone-generation': randomBytes(24).toString('hex'),
  };
  const runtime = join(scratch, 'runtime');
  for (const [name, value] of Object.entries(files)) {
    writeFileSync(join(runtime, name), value, { mode: 0o600 });
  }
  if (publicMode) {
    // Run as the shipped image user with a supplemental group for its mounts.
    const generation = '..2026_01_01_00_00_00.123456789';
    const names = readdirSync(runtime);
    mkdirSync(join(runtime, generation), { mode: 0o750 });
    // walk.sh uses umask 077. Grant only the runtime group access explicitly.
    chmodSync(runtime, 0o750);
    chmodSync(join(runtime, generation), 0o750);
    chmodSync(join(scratch, 'phones'), 0o770);
    for (const name of names) {
      chmodSync(join(runtime, name), 0o640);
      renameSync(join(runtime, name), join(runtime, generation, name));
      symlinkSync('..data/' + name, join(runtime, name));
    }
    symlinkSync(generation, join(runtime, '..data'));
  }
}

async function withReplicaRouter(wire, run) {
  const cert = readFileSync(join(scratch, 'runtime/tls.crt'));
  const agent = new Agent({ ca: cert, keepAlive: false });
  const select = async index => {
    const response = await fetch(`http://${wire}:9446/select/${replicas[index]}`, {
      method: 'POST', signal: AbortSignal.timeout(5000),
    });
    check(response.status === 204, 'could not select the fixture replica');
  };
  function api(path, { method = 'GET', headers = {}, data } = {}) {
    const body = data === undefined ? undefined : JSON.stringify(data);
    return new Promise((resolve, reject) => {
      const r = httpsRequest(appOrigin + path, {
        hostname: wire, servername: appHost, agent, method, timeout: 20_000,
        headers: {
          ...headers, Host: new URL(appOrigin).host,
          ...(body ? { 'Content-Type': 'application/json', 'Content-Length': Buffer.byteLength(body) } : {}),
        },
      }, async res => {
        try {
          const chunks = [];
          for await (const chunk of res) chunks.push(chunk);
          const raw = Buffer.concat(chunks).toString();
          resolve({ status: res.statusCode, replica: res.headers['x-proof-replica'], headers: res.headers, json: () => JSON.parse(raw) });
        } catch (error) {
          reject(error);
        }
      });
      r.on('error', reject);
      r.on('timeout', () => r.destroy());
      r.end(body);
    });
  }
  async function ready(index) {
    await select(index);
    await waitFor(replicas[index], async () => {
      const response = await api('/healthz').catch(() => null);
      return response?.status === 200 && response.replica === replicas[index];
    });
  }
  try {
    await ready(0);
    await ready(1);
    await run({
      select, api,
      async restart(index) {
        await compose('restart ' + replicas[index], 'restart', '--timeout', '9', replicas[index]);
        await ready(index);
      },
      async restartBoth(whileStopped) {
        await compose('stop both approval programs', 'stop', '--timeout', '9', ...replicas);
        await whileStopped();
        await compose('start both approval programs again', 'start', ...replicas);
        for (const index of replicas.keys()) {
          await ready(index);
        }
      },
    });
  } finally {
    agent.destroy();
  }
}

async function database(action, label) {
  const output = await compose('approval database ' + action, 'exec', '-T',
    '-e', `WALK_DB_ACTION=${action}`, '-e', `WALK_ROW=${label}`,
    'wire', '/walk/bin/walk-db', '-test.run=^TestWalkDatabaseControl$', '-test.v');
  const state = /(?:^|\n)WALK_DB_STATE (saved|active|pending|revoked|restored|aged)(?:\n|$)/.exec(output);
  check(state, 'database fixture returned no recognized result');
  return state[1];
}

async function noCallbackQueryInLogs(service, values) {
  const id = await compose('locate ' + service, 'ps', '--quiet', service);
  let logs;
  try {
    logs = await exec('docker', ['logs', id], { timeout: 5000, maxBuffer: 1024 * 1024 });
  } catch {
    throw new ProofFailure(`could not inspect the app logs from ${service}`);
  }
  for (const output of [logs.stdout, logs.stderr]) {
    check(!output.includes(callbackPath + '?') && !values.some(value => output.includes(value)),
      `callback query appeared in app logs from ${service}`);
  }
}

async function proveRejectedCallbacksDoNotLog(router) {
  for (const [index, service] of replicas.entries()) {
    await router.select(index);
    const boot = await router.api('/auth/bootstrap');
    check(boot.status === 200 && boot.headers['set-cookie']?.length === 1, 'callback proof could not start a browser');
    const browser = boot.headers['set-cookie'][0].split(';', 1)[0];
    const start = await router.api('/auth/login', {
      method: 'POST', headers: { Origin: appOrigin, Cookie: browser, [css]: boot.json().csrf },
    });
    check(start.status === 200 && start.headers['set-cookie']?.length === 1, 'callback proof could not start sign-in');
    const login = start.headers['set-cookie'][0].split(';', 1)[0];
    const state = new URL(start.json().authorizationURL).searchParams.get('state');
    check(state?.length === 43, 'callback proof did not get a browser-bound state');
    const code = 'synthetic-callback-code-' + randomBytes(16).toString('hex');
    const description = 'synthetic-callback-error-' + randomBytes(16).toString('hex');
    const headers = { Cookie: `${browser}; ${login}`, Accept: 'text/html' };
    const malformed = await router.api(`${callbackPath}?error_description=${description}&code=%ZZ`, { headers });
    const rejected = await router.api(`${callbackPath}?${new URLSearchParams({ code, state })}`, { headers });
    check(malformed.status === 403 && rejected.status === 403 && rejected.replica === service,
      'callback proof did not receive its two refusals from the chosen copy');
    await noCallbackQueryInLogs(service, [code, state, description]);
  }
  pass('callback logs', 'Neither app copy logged the query on malformed callbacks or rejected code exchanges.');
}

const button = (page, name) => page.getByRole('button', { name, exact: true });
const heading = (page, name) => page.getByRole('heading', { name, exact: true }).waitFor();
const removeThisPhone = page => page.getByRole('button', { name: /^Remove this phone(?: set up .+)?$/ });
const pass = (step, observation) => console.log(`PASS ${step} · ${observation}`);

async function newPhone(browser, savedCredential) {
  const context = await browser.newContext({
    viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true,
    ignoreHTTPSErrors: true, serviceWorkers: 'block',
  });
  // The explicit tap makes the mobile challenge deterministic. The separate
  // portal browser fixture also covers the automatic opening path.
  await context.addInitScript(() => {
    if (window.PublicKeyCredential) {
      PublicKeyCredential.isUserVerifyingPlatformAuthenticatorAvailable = async () => false;
    }
  });
  const hits = { identity: 0, starts: 0 };
  context.on('request', req => {
    const url = new URL(req.url());
    if (url.origin === identityOrigin) hits.identity++;
    if (url.origin === appOrigin && url.pathname === '/auth/login' && req.method() === 'POST') hits.starts++;
  });
  await context.route('**/*', route => {
    const origin = new URL(route.request().url()).origin;
    return origin === appOrigin || origin === identityOrigin ? route.continue() : route.abort();
  });
  const phone = { context, hits };
  await attachPage(phone, savedCredential);
  return phone;
}

async function attachPage(phone, savedCredential) {
  const page = await phone.context.newPage();
  page.setDefaultTimeout(15_000);
  const cdp = await phone.context.newCDPSession(page);
  await cdp.send('WebAuthn.enable');
  const { authenticatorId } = await cdp.send('WebAuthn.addVirtualAuthenticator', {
    options: {
      protocol: 'ctap2', ctap2Version: 'ctap2_1', transport: 'internal', hasResidentKey: true, hasUserVerification: true,
      isUserVerified: true, automaticPresenceSimulation: true,
    },
  });
  if (savedCredential) await cdp.send('WebAuthn.addCredential', { authenticatorId, credential: savedCredential });
  Object.assign(phone, { page, cdp, authenticatorId });
}

async function credentialOf(phone) {
  const { credentials } = await phone.cdp.send('WebAuthn.getCredentials', { authenticatorId: phone.authenticatorId });
  check(credentials.length === 1, 'expected one credential on the synthetic phone');
  return credentials[0];
}

const absolute = path => appOrigin + path;
const pathname = target => new URL(target).pathname;
const isPath = (target, origin, path) => {
  const url = new URL(target);
  return url.origin === origin && url.pathname === path;
};

async function withWalk(browser, stack, router, wire) {
  const { setup, fixture, request } = stack;
  const user = 'walk';
  const control = async (path, method = 'GET') => {
    const response = await fetch(`http://${wire}:9446/${path}`, { method, signal: AbortSignal.timeout(5000) });
    check(response.ok, 'stand-in operator control refused');
    return response.status === 204 ? null : response.json();
  };
  const asks = await control('cases');
  const path = label => `${asksPath}/${asks[label].id}`;
  const shot = async (phone, file) => {
    check(new URL(phone.page.url()).origin === appOrigin, 'refused to capture a non-approval page');
    await phone.page.screenshot({ path: join(process.env.WALK_SHOTS, file + '.png'), animations: 'disabled' });
  };
  const phones = [];
  async function phone(credential) {
    const created = await newPhone(browser, credential);
    phones.push(created);
    return created;
  }
  async function visit(p, label, replica) {
    if (replica !== undefined) await router.select(replica);
    const response = await p.page.goto(absolute(path(label)));
    if (replica !== undefined) {
      check(response.headers()['x-proof-replica'] === replicas[replica], 'browser request did not reach the selected copy');
    }
    return response;
  }
  async function onRequest(p, label) {
    await heading(p.page, asks[label].question);
    check(p.page.url() === absolute(path(label)), 'the browser did not return to the original exact link');
  }
  async function login(p, { start = setupButton, expected = 1, label = 'signed-out setup', allowRefusal = false } = {}) {
    const previous = p.hits.starts;
    await button(p.page, start).click();
    const consent = p.page.locator('ak-stage-consent button[type="submit"]');
    const password = p.page.locator('ak-stage-password input[type="password"]');
    const signIn = p.page.locator('ak-stage-identification input[name="uidField"]').or(password);
    const recovery = p.page.getByRole('heading', { name: 'Couldn’t finish sign-in', exact: true });
    const setupPage = () => p.page.waitForURL(url => isPath(url.href, appOrigin, '/phone/setup'));
    let passwords = 0;
    let consented = false;
    for (;;) {
      const next = await browserStep('wait for consent, setup or sign-in', () => Promise.race([
        setupPage().then(() => 'setup'),
        consent.waitFor({ state: 'visible' }).then(() => 'consent'),
        signIn.first().waitFor({ state: 'visible' }).then(() => 'password'),
        recovery.waitFor().then(() => 'recovery'),
      ]));
      if (next === 'setup') break;
      if (next === 'recovery') {
        check(allowRefusal, `${label}: callback refused after ${passwords} password submissions`);
        check(p.hits.starts === previous + 1, `${label}: refusal did not follow exactly one approval authorization`);
        return { passwords, refused: true };
      }
      if (next === 'consent') {
        check(!consented, `${label}: consent repeated after ${passwords} password submissions`);
        await consent.click();
        await consent.waitFor({ state: 'hidden' });
        consented = true;
      } else {
        check(passwords < expected, `${label}: Authentik asked for another password after ${passwords} submissions (expected ${expected})`);
        await enterPassword(p.page, user, setup.password);
        passwords++;
        await password.waitFor({ state: 'hidden' });
      }
    }
    await heading(p.page, 'Set up this phone');
    check(p.hits.starts === previous + 1, `${label}: setup did not start exactly one approval authorization flow`);
    if (allowRefusal) return { passwords, refused: false };
    check(passwords === expected, `${label}: got ${passwords} password submissions, expected ${expected}`);
    pass('password', `${label}: ${passwords} password submission(s), one authorization flow, setup reached.`);
  }
  async function setupTime(p) {
    const setup = (await p.context.cookies(appOrigin)).find(item => item.name === setupCookie);
    check(setup?.expires > 0, 'setup did not issue an expiring cookie');
    // The server sets the setup deadline to the verified auth_time plus five minutes.
    return setup.expires - 300;
  }
  async function setupAuthTime(p) {
    const { unix } = await control('auth-time');
    check(unix > 0 && Math.abs(await setupTime(p) - unix) < 2,
      'the setup deadline did not match the reported authentication timestamp');
    return unix;
  }
  let enrolled = 0;
  async function enroll(p, label) {
    await button(p.page, 'Use Face ID on this phone').click();
    await onRequest(p, label);
    await p.page.getByText('You will get a push that a phone was added.', { exact: true }).waitFor();
    const { notices } = await control('counts');
    check(notices === ++enrolled, 'the operator did not receive exactly one notice per enrolled phone');
  }
  async function signUp(p, label) {
    await visit(p, label, 0);
    await login(p);
    await enroll(p, label);
  }
  async function cold(p, label, replica) {
    await p.context.clearCookies({ name: approvalCookie });
    await visit(p, label, replica);
    await heading(p.page, 'Open your request');
    await button(p.page, 'Open with Face ID').click();
    await onRequest(p, label);
  }
  async function sessionCookie(p) {
    const cookie = (await p.context.cookies(appOrigin)).find(item => item.name === approvalCookie);
    check(cookie, 'the browser did not have an approval session');
    return approvalCookie + '=' + cookie.value;
  }
  async function pageJSON(p, label, replica, cookie) {
    await router.select(replica);
    const response = await router.api(path(label), {
      headers: { Accept: 'application/json', Cookie: cookie ?? await sessionCookie(p) },
    });
    check(response.replica === replicas[replica], 'API read did not reach the selected copy');
    return response;
  }
  async function answerInput(p, label, replica) {
    await sleep(550);
    const response = await pageJSON(p, label, replica);
    check(response.status === 200, `could not prepare the synthetic ${label} answer (HTTP ${response.status})`);
    const { digest, csrf } = response.json();
    check(typeof digest === 'string' && typeof csrf === 'string', 'approval page lacked its answer fields');
    return { label, csrf, data: { digest, decision: 'deny' } };
  }
  async function send(p, saved, replica, cookie) {
    await router.select(replica);
    const response = await router.api(path(saved.label) + '/answer', {
      method: 'POST', data: saved.data,
      headers: { Origin: appOrigin, [css]: saved.csrf, Cookie: cookie ?? await sessionCookie(p) },
    });
    check(response.replica === replicas[replica], 'answer did not reach the selected copy');
    return response;
  }
  async function answer(p, label, choice, intercept = false) {
    const routePath = '**' + path(label) + '/answer';
    // The walk captures the script's JSON. The browser also supports Deny
    // through the native form before the deferred script has initialized.
    await browserStep(`initialize the ${label} answer script`, () =>
      p.page.locator('#approve[data-ready]').waitFor({ state: 'attached' }));
    let payload;
    await p.page.route(routePath, async route => {
      payload = { label, csrf: await route.request().headerValue(css), data: route.request().postDataJSON() };
      if (intercept) {
        await route.fulfill({ status: 403, json: {} });
      } else {
        await route.continue();
      }
    }, { times: 1 });
    const [response] = await Promise.all([
      browserStep(`receive ${choice} on ${label}`, () =>
        p.page.waitForResponse(res => pathname(res.url()) === path(label) + '/answer')),
      browserStep(`tap ${choice} on ${label}`, () => button(p.page, choice).tap()),
    ]);
    check(payload?.csrf && payload.data.decision === choice.toLowerCase(), 'browser did not send the selected answer');
    if (!intercept) {
      check(response.status() === 200, `${choice} returned HTTP ${response.status()}`);
      const receipt = await response.json();
      check(receipt.answer.approved === (choice === 'Approve'), 'operator returned an unexpected answer');
      await browserStep(`display the ${choice} receipt on ${label}`, () =>
        heading(p.page, choice === 'Approve' ? 'Approved. Your answer is saved.' : 'Denied. Your answer is saved.'));
    }
    return payload;
  }
  async function loginSessions() {
    return (await fixture('sessions', { user })).sessions;
  }
  const matchingSessions = (a, b) => JSON.stringify(a) === JSON.stringify(b);
  async function grants() {
    return (await fixture('grants', { user })).grants;
  }
  async function newGrant(previous) {
    const latest = (await grants()).filter(grant => !previous.includes(grant));
    check(latest.length === 1, 'setup did not create exactly one approval refresh grant');
    return latest[0];
  }
  async function refresh(grant, want) {
    const response = await request('/application/o/token/', { form: {
      grant_type: 'refresh_token', refresh_token: grant, client_id: 'approval', client_secret: setup.clients.approval,
    } });
    if (want === 'refused') {
      check(response.status === 400 && response.json?.error === 'invalid_grant',
        'the original Authentik grant was not refused with invalid_grant');
    } else {
      return issued(response);
    }
  }
  async function preRemoval(p, label) {
    return { data: await answerInput(p, label, 0), cookie: await sessionCookie(p) };
  }
  async function refused(label, p, saved, kind = 'authorization') {
    const before = await control('counts');
    const statuses = [];
    for (const replica of [0, 1]) {
      await sleep(550);
      const read = await pageJSON(p, label, replica, saved.cookie);
      const write = await send(p, saved.data, replica, saved.cookie);
      const expected = kind === 'outage' ? [403, 503] : [403];
      check(expected.includes(read.status) && expected.includes(write.status),
        `${kind} on ${replicas[replica]} returned read HTTP ${read.status} and answer HTTP ${write.status}`);
      statuses.push(`${read.status}/${write.status}`);
    }
    const after = await control('counts');
    check(before.reads === after.reads && JSON.stringify(before.writes) === JSON.stringify(after.writes),
      'a refused read or answer reached the operator');
    return statuses.join(' and ');
  }
  async function revoked(label, p, saved) {
    await refused(label, p, saved);
    const hits = p.hits.identity;
    const savedKey = await credentialOf(p);
    await p.context.clearCookies({ name: approvalCookie });
    for (const replica of [0, 1]) {
      // A refused app can signal Chromium to forget the credential.
      // Give each copy an independent assertion from the original key.
      await p.page.close();
      await attachPage(p, savedKey);
      await visit(p, label, replica);
      const [blocked] = await Promise.all([
        p.page.waitForResponse(res => pathname(res.url()) === '/phone/open/finish'),
        button(p.page, 'Open with Face ID').click(),
      ]);
      check(blocked.status() === 403 && blocked.headers()['x-proof-replica'] === replicas[replica],
        'removed passkey reopened the request or reached the wrong replica');
      // Keep the mobile action from a late UI transition crossing replica selection.
      await heading(p.page, 'This phone can’t open requests');
    }
    check(p.hits.identity === hits, 'refused phone contacted Authentik from the browser');
  }
  async function tally() {
    const { writes } = await control('counts');
    check(writes.approve === 1 && writes.deny === 1 && Object.values(writes).reduce((a, b) => a + b, 0) === 2,
      'operator writes were not exactly one Approve and one Deny');
  }

  let step = '1';
  try {
    // 1 and 2. Transfer only the virtual platform credential to a new browser.
    const defaults = await fixture('default-flow');
    const first = await phone();
    await visit(first, 'first', 0);
    await heading(first.page, 'Open your request');
    await shot(first, '01-exact-link');
    const [callback] = await Promise.all([
      first.page.waitForRequest(req => isPath(req.url(), appOrigin, callbackPath)),
      login(first),
    ]);
    const callbackQuery = new URL(callback.url()).searchParams;
    const callbackSecrets = ['code', 'state'].map(name => callbackQuery.get(name));
    check(callbackSecrets.every(value => value?.length > 0), 'successful callback lacked its code or state');
    await noCallbackQueryInLogs(replicas[0], callbackSecrets);
    await shot(first, '01-face-id-setup');
    await enroll(first, 'first');
    if (publicMode) {
      const markers = readdirSync(join(scratch, 'phones'));
      check(markers.length === 1 && /^[0-9a-f]{64}$/.test(markers[0]), 'public entry point did not write to the fixed allow mount');
      pass('fixed mounts', 'The shipped public entry point read its fixed config mount and wrote its first allow file to the fixed shared mount.');
    }
    await shot(first, '01-back-to-the-same-request');
    const initiallyUnsigned = await phone();
    check((await authorize(initiallyUnsigned.page, attempt(identityOrigin, 'other'), { observePrompt: true })) === null,
      'the other app did not request sign-in in a separate browser immediately after setup');
    await initiallyUnsigned.context.close();
    pass(1, 'The exact request link offered Set it up. One password submission and a verified virtual passkey returned to the same URL.');
    step = '2 and 9';
    const beforeOpens = await loginSessions();
    check(beforeOpens.length === 1, 'the setup browser did not create one Authentik session');
    const trial = await phone(await credentialOf(first));
    check((await trial.context.cookies()).length === 0, 'cold browser started with cookies');
    await cold(trial, 'approve', 0);
    await shot(trial, '02-cold-open');
    const approved = await answer(trial, 'approve', 'Approve');
    await shot(trial, '02-approve-receipt');
    const sessionBeforeRestart = (await trial.context.cookies(appOrigin)).find(item => item.name === approvalCookie)?.value;
    check(sessionBeforeRestart, 'cold open did not issue an app session');
    await router.restart(0);
    await visit(trial, 'deny', 0);
    await onRequest(trial, 'deny');
    check((await trial.context.cookies(appOrigin)).find(item => item.name === approvalCookie)?.value === sessionBeforeRestart,
      'the restarted copy did not accept the existing session');
    await visit(trial, 'deny', 1);
    await onRequest(trial, 'deny');
    await shot(trial, '02-warm-open');
    const denied = await answer(trial, 'deny', 'Deny');
    await shot(trial, '02-deny-receipt');
    check(trial.hits.identity === 0, 'cold/warm browser contacted Authentik');
    await tally();
    pass(2, 'A cookie-free cold open used the passkey and a warm open reused the app session across both copies. Zero browser requests to Authentik. Approve and Deny each made one operator write.');
    pass(9, 'Copy A restarted between cold Approve and warm Deny. Both the restarted copy and copy B served the warm request using the existing app session.');

    step = '3';
    // 3. Measure Authentik's session table before and after independent app use.
    for (const replica of [0, 1, 0]) await cold(trial, 'other', replica);
    check(trial.hits.identity === 0, 'repeat opens contacted Authentik from the browser');
    check(matchingSessions(beforeOpens, await loginSessions()), 'approval opens changed the existing Authentik session or expiry');
    const normalAuthCookie = (await first.context.cookies(identityOrigin)).find(item => item.name === identityCookie);
    check(normalAuthCookie?.expires === -1, 'setup did not leave Authentik’s normal browser-session cookie');
    check(await authorize(first.page, attempt(identityOrigin, 'other'), { observePrompt: true }),
      'the other app did not reuse the setup browser’s Authentik sign-in');
    check((await authorize(trial.page, attempt(identityOrigin, 'other'), { observePrompt: true })) === null,
      'the previously unsigned browser opened the other app without its sign-in');
    const ended = await request(`/api/v3/core/authenticated_sessions/${beforeOpens[0][0]}/`, {
      method: 'DELETE', bearer: setup.admin,
    });
    check(ended.status === 204 && (await loginSessions()).length === 0, 'could not end the setup browser’s Authentik session');
    const newIdentityHits = trial.hits.identity;
    await cold(trial, 'other', 1);
    check(trial.hits.identity === newIdentityHits && (await loginSessions()).length === 0,
      'passkey open after Authentik logout made a new Authentik session');
    check((await authorize(first.page, attempt(identityOrigin, 'other'), { observePrompt: true })) === null,
      'the former setup browser bypassed sign-in after its Authentik session ended');
    check(matchingSessions(defaults, await fixture('default-flow')), 'the default Authentik flows changed');
    pass(3, 'Setup left an ordinary browser-session cookie and other-app SSO worked in that browser until the Authentik session was deleted. The unsigned browser and the signed-out setup browser both saw the other app’s sign-in. Several approval opens kept session IDs and expiries unchanged and created zero sessions after deletion.');

    step = '4';
    // 4. Capture genuine browser submissions, then exercise refusal paths.
    // The repeat of a sent request carries the original browser session.
    await trial.page.goto(absolute(path('stale')));
    // Cold opens rotated the app cookie. Replay the used approval against the
    // original cookie so the test exercises the spent challenge itself.
    const original = approvalCookie + '=' + sessionBeforeRestart;
    check((await send(trial, approved, 1, original)).status === 403, 'used Approve assertion was accepted again');
    const repeated = await send(trial, denied, 0, original);
    check([200, 403, 409].includes(repeated.status), 'repeated Deny did not return a receipt or refusal');
    await onRequest(trial, 'stale');
    const stale = await answer(trial, 'stale', 'Approve', true);
    const staleAt = Date.now();
    const beforeSecond = await grants();
    const second = await phone();
    await signUp(second, 'borrowed');
    const secondGrant = await newGrant(beforeSecond);
    await visit(trial, 'changed', 0);
    const changed = await answer(trial, 'changed', 'Approve', true);
    await control('change', 'POST');
    check((await send(trial, changed, 1)).status === 403, 'changed request accepted an earlier approval');
    await visit(trial, 'borrowed', 0);
    const borrowed = await answer(trial, 'borrowed', 'Approve', true);
    const receiver = await answerInput(second, 'borrowed', 1);
    check((await send(second, { ...borrowed, csrf: receiver.csrf }, 1)).status === 403,
      'a different enrolled phone used the first phone’s assertion');
    await sleep(Math.max(0, 122_000 - (Date.now() - staleAt)));
    check((await send(trial, stale, 1)).status === 403, 'stale passkey challenge was accepted');
    await tally();
    pass(4, 'Used approval, changed request, a challenge held beyond two minutes, another phone’s assertion, and a repeated send made zero extra operator writes.');

    step = '5';
    // 5. Keep a valid app cookie and an unmodified answer across each change.
    const gate = await preRemoval(second, 'restricted');
    check((await fixture('remove-group', { user })).removed, 'could not remove the fixture group');
    const groupRefusal = await refused('restricted', second, gate, 'group removal');
    await fixture('add-group', { user });
    check((await pageJSON(second, 'restricted', 0)).status === 200, 'restoring the group did not restore the read control');
    check((await fixture('set-active', { user, active: false })).active === false, 'could not disable the fixture account');
    const disabledRefusal = await refused('restricted', second, gate, 'account disabled');
    await refresh(secondGrant, 'refused');
    check((await fixture('set-active', { user, active: true })).active === true, 'could not restore the fixture account for later steps');
    await tally();
    pass(5, `Group removal refused read/answer with HTTP ${groupRefusal} on the two copies. Account disable refused read/answer with HTTP ${disabledRefusal}, and the grant returned invalid_grant. Zero operator calls for either refusal.`);

    // Retire the two records used before disable so later cases have free
    // enrollment slots even when Authentik has already invalidated their grants.
    for (const old of [trial, second]) {
      await old.page.goto(absolute('/phone/this'));
      await heading(old.page, 'This phone');
      await removeThisPhone(old.page).click();
      await heading(old.page, 'Phone removed');
    }

    step = '6';
    // 6. Use a fresh enrolled phone and directly check its original grant.
    let previousGrants = await grants();
    const up = await phone();
    await visit(up, 'remove', 0);
    await login(up);
    const upAuthTime = await setupAuthTime(up);
    await enroll(up, 'remove');
    const upGrant = await newGrant(previousGrants);
    await refresh(upGrant, 'working');
    check(await database('backup', 'up') === 'saved', 'could not copy the original phone row');
    const upSaved = await preRemoval(up, 'remove');
    await up.page.goto(absolute('/phone/this'));
    await heading(up.page, 'This phone');
    await removeThisPhone(up.page).click();
    await heading(up.page, 'Phone removed');
    await shot(up, '06-removed');
    await refresh(upGrant, 'refused');
    check(await database('status', 'up') === 'revoked', 'removal did not persist revocation proof');
    await revoked('remove', up, upSaved);
    pass(6, 'With Authentik up, the UI said Phone removed, the original refresh returned invalid_grant, and both copies refused the phone’s read and answer. The passkey could not reopen the exact link.');

    step = '7';
    // 7. Stop the actual Authentik HTTP service while keeping its data and worker.
    previousGrants = await grants();
    const away = await phone();
    await signUp(away, 'outage');
    const awayGrant = await newGrant(previousGrants);
    await refresh(awayGrant, 'working');
    check(await database('backup', 'outage') === 'saved', 'could not snapshot the pre-outage phone row');
    const awaySaved = await preRemoval(away, 'outage');
    await compose('stop Authentik server', 'stop', '--timeout', '5', 'server');
    check((await request('/-/health/ready/')).status === 502, 'Authentik was still serving during the outage');
    await refused('outage', away, awaySaved, 'outage');
    await router.select(0);
    await away.page.goto(absolute('/phone/this'));
    await heading(away.page, 'This phone');
    await removeThisPhone(away.page).click();
    await heading(away.page, 'Removal isn’t finished yet');
    await shot(away, '07-removal-pending');
    const directions = await away.page.locator('#feedback-text').textContent();
    check(directions.includes('Directory, then Users. Open your account, choose Credentials / Tokens, then OAuth Refresh Tokens.'),
      'the removal page did not name the Authentik menus tested below');
    const authAdmin = await away.page.getByRole('link', { name: 'Open Authentik', exact: true }).getAttribute('href');
    check(authAdmin === identityOrigin + '/if/admin/', 'removal did not link to the disposable Authentik admin interface');
    await refused('outage', away, awaySaved, 'outage');
    check(await database('status', 'outage') === 'pending', 'outage removal was not marked pending');
    const awayKey = await credentialOf(away);
    await away.page.close();

    step = '7a';
    check(await database('save-pending', 'outage') === 'saved', 'could not copy the pending tombstone');
    await router.restartBoth(async () => {
      // Restore while both retry workers are stopped. On startup the copies
      // have the active ciphertext and no memory of the unfinished removal.
      check(await database('restore', 'outage') === 'restored' && await database('status', 'outage') === 'active',
        'could not restore the active phone while both copies were stopped');
    });
    await compose('start Authentik server', 'start', 'server');
    await waitFor('Authentik to be ready after the outage',
      async () => (await request('/-/health/ready/').catch(() => null))?.status === 200, 50_000, 1000);
    await refresh(awayGrant, 'working');
    await attachPage(away, awayKey);
    await revoked('outage', away, awaySaved);
    pass('7a', 'With the old active row restored, both restarted copies refused reopening, reading and answering while Authentik still accepted the grant.');

    step = '7';
    await away.page.close();
    check(await database('restore', 'outage-pending') === 'restored' && await database('status', 'outage') === 'pending',
      'could not restore the pending tombstone for the unattended retry');
    await waitFor('the unattended removal to finish',
      async () => await database('status', 'outage') === 'revoked', 65_000, 2000);
    await refresh(awayGrant, 'refused');
    check(await database('restore', 'outage') === 'restored' && await database('status', 'outage') === 'active',
      'original sealed row was not restored');
    await attachPage(away, awayKey);
    await revoked('outage', away, awaySaved);
    pass(7, 'With Authentik stopped, both copies refused reads and answers and the page said Removal isn’t finished yet. After the page closed and Authentik restarted, the background retry revoked the grant. Restoring the old sealed row did not restore phone access.');

    step = '8';
    // 8. Expire only the phone record. Authentik still accepts its actual grant.
    previousGrants = await grants();
    const expiry = await phone();
    await signUp(expiry, 'expiry');
    const lastSignIn = Date.now();
    const expiryGrant = await newGrant(previousGrants);
    check(await database('backup', 'expiry') === 'saved', 'could not find the phone to age');
    const expirySaved = await preRemoval(expiry, 'expiry');
    const expiredCredential = await credentialOf(expiry);
    check(await database('age', 'expiry') === 'aged', 'could not reseal the older phone');
    await refresh(expiryGrant, 'working');
    await refused('expiry', expiry, expirySaved);
    await expiry.context.clearCookies({ name: approvalCookie });
    await visit(expiry, 'expiry', 1);
    await button(expiry.page, 'Open with Face ID').click();
    await heading(expiry.page, 'This phone can’t open requests');
    await shot(expiry, '08-thirty-day-refusal');
    // Retain the ordinary Authentik cookie and let its sign-in age past the
    // provider's max_age so this tests actual reauthentication in that browser.
    await sleep(Math.max(0, 122_000 - (Date.now() - lastSignIn)));
    check((await expiry.context.cookies(identityOrigin)).some(item => item.name === identityCookie),
      'the older Authentik session lost its browser cookie before the setup attempt');
    await login(expiry, { start: 'Sign in again', label: 'Authentik session older than 120 seconds' });
    await enroll(expiry, 'expiry');
    const { credentials } = await expiry.cdp.send('WebAuthn.getCredentials', { authenticatorId: expiry.authenticatorId });
    // The app can signal an unknown credential to Chromium. If this virtual
    // authenticator kept it, remove it so the admin case selects the new key.
    if (credentials.some(item => item.credentialId === expiredCredential.credentialId)) {
      await expiry.cdp.send('WebAuthn.removeCredential', {
        authenticatorId: expiry.authenticatorId, credentialId: expiredCredential.credentialId,
      });
    }
    await credentialOf(expiry);
    await shot(expiry, '08-original-request-after-sign-in');
    pass(8, 'The fixture resealed the real enrolled row with a setup time just over 30 days old. Its Authentik grant still refreshed, both copies refused, and one sign-in with passkey setup returned to the same request.');

    step = '10';
    // 10. Follow the UI labels and delete from Authentik itself.
    const renewedGrant = await newGrant([...previousGrants, expiryGrant]);
    const admin = await phone();
    const renewSaved = await preRemoval(expiry, 'expiry');
    await deleteFromAdmin(admin.page, authAdmin, setup.admin_password);
    await refresh(renewedGrant, 'refused');
    await revoked('expiry', expiry, renewSaved);
    await tally();
    pass(10, 'Authentik showed Directory → Users → the account → Credentials / Tokens → OAuth Refresh Tokens. Deleting the Approvals row there refused its refresh and cut off both copies. The removal page names the same menus.');

    step = 'password cases';
    await up.page.goto(identityOrigin + '/proof/session-check');
    check(await signedIn(up.page, user),
      'browser A no longer held its original Authentik sign-in');
    check(Date.now() / 1000 - upAuthTime > 120, 'browser A sign-in had not yet aged past 120 seconds');
    const browserAIdentity = (await up.context.cookies(identityOrigin)).find(item => item.name === identityCookie);
    const delayed = await phone();
    let callbacks = 0;
    await delayed.page.route(url => isPath(url.href, appOrigin, '/auth/callback'), async route => {
      callbacks++;
      await sleep(10_000);
      await route.continue();
    }, { times: 1 });
    await visit(delayed, 'first', 0);
    const began = Date.now();
    await login(delayed, { label: 'signed out with a 10-second callback delay' });
    check(callbacks === 1, 'the callback was not delayed');
    const firstSetup = (await delayed.context.cookies(appOrigin)).find(item => item.name === setupCookie);
    const browserBAuthTime = await setupAuthTime(delayed);
    // A regenerated authentication timestamp would move the setup deadline.
    await sleep(5000);
    check(Date.now() - began < 120_000, 'the Authentik session already aged out before the warm case');
    check((await delayed.context.cookies(identityOrigin)).some(item => item.name === identityCookie),
      'the recent login did not establish an Authentik browser session');
    await delayed.context.clearCookies({ domain: appHost });
    await visit(delayed, 'first', 1);
    await login(delayed, { expected: 0, label: 'Authentik session under 120 seconds' });
    const reusedSetup = (await delayed.context.cookies(appOrigin)).find(item => item.name === setupCookie);
    check(firstSetup?.expires > 0 && reusedSetup?.expires > 0 &&
      Math.abs(firstSetup.expires - reusedSetup.expires) < 2,
      'reusing an Authentik session moved the setup deadline');

    step = 'two-browser auth_time';
    const browserBIdentity = (await delayed.context.cookies(identityOrigin)).find(item => item.name === identityCookie);
    check(browserAIdentity && browserBIdentity && browserAIdentity.value !== browserBIdentity.value,
      'the two browsers did not have distinct Authentik sessions');
    check(browserBAuthTime - upAuthTime > 120 && Date.now() / 1000 - browserBAuthTime < 120,
      'browser B did not establish a fresh sign-in while A was stale');
    await up.context.clearCookies({ domain: appHost });
    await visit(up, 'first', 0);
    const before = await control('auth-time');
    const retryAt = Math.floor(Date.now() / 1000);
    const result = await login(up, { label: 'stale browser A after fresh browser B', allowRefusal: true });
    const after = await control('auth-time');
    const retryAuthTime = after.sample === before.sample ? 'no ID token issued'
      : after.unix > 0 ? after.unix : 'missing from ID token';
    console.log(`auth_time: A original=${Math.floor(upAuthTime)}, B fresh=${Math.floor(browserBAuthTime)}, A retry=${retryAuthTime} (Unix seconds). A ${result.refused ? 'was refused' : 'reached setup'} after ${result.passwords} password submission(s).`);
    check(result.refused || result.passwords === 1,
      'SECURITY STOP: browser A reached setup without a password after browser B signed in');
    if (!result.refused) {
      check(after.sample === before.sample + 1 && after.unix >= retryAt && after.unix > browserBAuthTime &&
        Math.abs(await setupTime(up) - after.unix) < 2, 'A setup did not use the authentication timestamp from its own new sign-in');
    } else {
      check(!(await up.context.cookies(appOrigin)).some(item => item.name === setupCookie),
        'browser A received a set-up cookie despite the refusal');
    }
    pass('two-browser auth_time', 'Browser A needed its own fresh password sign-in or the portal refused setup.');
  } catch (error) {
    const reason = error instanceof ProofFailure ? error.message :
      error.name === 'TimeoutError' ? 'browser wait timed out' : 'unexpected operation error';
    throw new ProofFailure(`step ${step}: ${reason}`);
  } finally {
    await Promise.allSettled(phones.map(p => p.context.close()));
  }
}

async function deleteFromAdmin(page, adminURL, password) {
  await page.goto(adminURL);
  await enterPassword(page, 'admin', password);
  await page.waitForURL(url => isPath(url.href, identityOrigin, '/if/admin/'));
  const expand = button(page, 'Expand navigation');
  await expand.waitFor();
  await expand.click();
  const directory = page.getByText('Directory', { exact: true });
  await directory.waitFor({ state: 'visible' });
  const users = page.getByRole('link', { name: 'Users', exact: true });
  if (!await users.isVisible()) await directory.click();
  await users.click();
  await page.getByRole('link', { name: 'View details for proof-walk', exact: true }).click();
  await page.getByRole('tab', { name: 'Credentials / Tokens', exact: true }).click();
  await page.getByRole('tab', { name: 'OAuth Refresh Tokens', exact: true }).click();
  const table = page.locator('ak-user-oauth-refresh-token-list');
  const row = table.getByRole('row').filter({ has: page.getByRole('link', { name: 'Approvals', exact: true }) }).first();
  await row.getByRole('checkbox').check();
  const deletionForm = table.locator('ak-forms-delete-bulk');
  await browserStep('open the selected refresh token’s deletion dialog', () =>
    deletionForm.getByRole('button', { name: 'Delete', exact: true }).click());
  // Scope the confirmation to the modal's danger button inside Authentik's
  // spinner component. On a narrow viewport, use its keyboard activation.
  const confirm = deletionForm.getByRole('dialog').locator('ak-spinner-button.pf-m-danger button');
  await browserStep('find the admin confirmation button', () => confirm.waitFor({ state: 'visible' }));
  const [deletion] = await browserStep('confirm the selected refresh token’s deletion', () => Promise.all([
    page.waitForResponse(res => res.request().method() === 'DELETE' &&
      new URL(res.url()).origin === identityOrigin && /\/oauth2\/refresh_tokens\/[^/]+\/?$/.test(pathname(res.url()))),
    confirm.press('Enter'),
  ]));
  check(deletion.status() === 204, `Authentik admin deletion returned HTTP ${deletion.status()}`);
}

async function proveIsolation(services, probeServices) {
  const network = project + '_default';
  check(await docker('inspect the closed network', 'network', 'inspect',
    '--format', '{{.Internal}}', network) === 'true', 'the fixture network is not internal');
  for (const service of services) {
    const id = await compose('locate ' + service, 'ps', '--quiet', service);
    const networks = await docker('networks of ' + service, 'inspect',
      '--format', '{{range $key, $value := .NetworkSettings.Networks}}{{$key}} {{end}}', id);
    check(networks === network, service + ' is attached to a second network');
  }
  for (const service of probeServices) {
    await compose('prove external DNS and TCP are unreachable from ' + service, 'exec', '-T', service, '/walk/bin/wire', 'isolated');
  }
  pass('isolation', `Only the internal bridge is attached. External DNS and TCP failed from ${probeServices.join(', ')}.`);
}

async function provePublicMountRefusals() {
  const empty = join(scratch, 'other-mode');
  mkdirSync(empty, { mode: 0o750 });
  for (const root of ['/etc/dev-env-portal', '/etc/dev-env-approval-private']) {
    try {
      await exec('docker', [...composeArgs, 'run', '--rm', '--no-deps', '-T', '--volume', `${empty}:${root}:ro`, replicas[0]],
        { timeout: 10_000 });
    } catch (error) {
      const output = [error.stdout, error.stderr].join('\n');
      if (error.code === 1 && output.split('\n').includes('public phone approval runtime unavailable')) continue;
      throw new ProofFailure(`could not verify public startup refusal with ${root} mounted`);
    }
    throw new ProofFailure(`public startup accepted ${root} mounted`);
  }
  pass('mount refusal', 'The shipped public entry point refused each other mode’s config mount beside a valid public mount.');
}

async function main() {
  writeOperatorToken();
  await compose('start disposable gateways and browser', 'up', '--detach', 'wire', 'browser');
  const wire = await bridgeAddress('wire');
  const services = ['database', 'server', 'worker', 'approval-db', 'wire', 'browser'];
  await proveIsolation(services, ['wire', 'browser']);
  await withFixture(scratch, wire, project, async stack => {
    writeRuntime(stack.setup);
    if (publicMode) await provePublicMountRefusals();
    await compose('start both approval programs', 'up', '--detach', ...replicas);
    await proveIsolation([...services, ...replicas], replicas);
    await withReplicaRouter(wire, async router => {
      await proveRejectedCallbacksDoNotLog(router);
      const browser = await chromium.connect(`ws://${await bridgeAddress('browser')}:3000/`, { timeout: 20_000 });
      try {
        await browserStep('run the mobile approval walk', () => withWalk(browser, stack, router, wire));
      } finally {
        await browser.close();
      }
    });
  }, { appOrigin, identityOrigin, approvalSlug, walkFiles });
}

main().catch(error => {
  // Browser exceptions may include credentials, URLs or request data.
  console.error(error instanceof ProofFailure ? `FAIL ${error.message}` : 'FAIL unexpected disposable approval walk error');
  process.exitCode = 1;
});
