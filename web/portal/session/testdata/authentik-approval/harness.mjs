import { execFile } from 'node:child_process';
import { createHash, randomBytes } from 'node:crypto';
import { readFileSync } from 'node:fs';
import { request as httpRequest } from 'node:http';
import { Agent, createServer, request as httpsRequest } from 'node:https';
import { isIPv4 } from 'node:net';
import { join } from 'node:path';
import { setTimeout as sleep } from 'node:timers/promises';
import { promisify } from 'node:util';
import { chromium } from 'playwright-core';

const exec = promisify(execFile);
const authorizePath = '/application/o/authorize/';
const sessionCookie = 'authentik_session';
const errors = new Set([
  'access_denied', 'invalid_client', 'invalid_grant', 'invalid_request', 'invalid_scope',
  'invalid_token', 'unauthorized_client', 'unsupported_grant_type', 'login_required',
]);

export class ProofFailure extends Error {}

export function requireProof(condition, label) {
  if (!condition) throw new ProofFailure(label);
}

export function secret() {
  return randomBytes(32).toString('base64url');
}

export function describe(response) {
  const error = response.json?.error;
  requireProof(!error || errors.has(error), 'OAuth endpoint returned an unrecognized error');
  return `HTTP ${response.status}${error ? ` ${error}` : ''}`;
}

export function issued(response, { refresh = false } = {}) {
  requireProof(response.status === 200 && response.json?.token_type === 'Bearer' &&
    !response.json.error && typeof response.json.access_token === 'string' && response.json.access_token.length > 0 &&
    response.json.expires_in === 300 &&
    (!refresh || (typeof response.json.refresh_token === 'string' && response.json.refresh_token.length > 0)),
    'expected a five-minute bearer grant');
  return response.json;
}

export function refusedGrant(response, error) {
  requireProof(response.status === 400 && (!error || response.json?.error === error) &&
    !['access_token', 'refresh_token', 'id_token'].some(key => key in (response.json ?? {})),
    `expected HTTP 400${error ? ' ' + error : ''} without a grant (got ${describe(response)})`);
}

async function waitFor(run, description, budget, interval) {
  const until = Date.now() + budget;
  do {
    const ready = await run();
    if (ready) return ready;
    await sleep(interval);
  } while (Date.now() < until);
  throw new ProofFailure(`timed out waiting for ${description}`);
}

function relay(upstream, incoming, outgoing) {
  if (incoming.url.startsWith('/proof/')) {
    outgoing.writeHead(200, { 'Content-Type': 'text/plain', 'Cache-Control': 'no-store' });
    outgoing.end('Disposable proof callback');
    return;
  }
  const headers = { ...incoming.headers, 'x-forwarded-proto': 'https' };
  delete headers.connection;
  const request = httpRequest({
    hostname: upstream, port: 9000, method: incoming.method, path: incoming.url, headers,
  }, response => {
    outgoing.writeHead(response.statusCode, response.headers);
    response.pipe(outgoing);
  });
  request.setTimeout(10_000, () => request.destroy());
  request.on('error', () => {
    if (!outgoing.headersSent) outgoing.writeHead(502);
    outgoing.end();
  });
  incoming.on('aborted', () => request.destroy());
  incoming.pipe(request);
}

export async function browserStep(label, run) {
  try {
    return await run();
  } catch (error) {
    if (error instanceof ProofFailure) throw error;
    // Playwright diagnostics can embed form values and navigation URLs.
    throw new ProofFailure(`${label} (${error.name === 'TimeoutError' ? 'timed out' : 'browser error'})`);
  }
}

export async function withFixture(scratch, upstream, project, run, { appOrigin, identityOrigin = 'https://identity.approval.test:9444', approvalSlug, walkFiles = [] } = {}) {
  requireProof(isIPv4(upstream) && /^(10\.|172\.(1[6-9]|2[0-9]|3[01])\.|192\.168\.)/.test(upstream),
    'expected a private Docker bridge address');
  const cert = readFileSync(join(scratch, appOrigin ? 'wire/identity.crt' : 'tls.crt'));
  let server;
  let origin = identityOrigin;
  if (!appOrigin) {
    const key = readFileSync(join(scratch, 'tls.key'));
    server = createServer({ key, cert }, (incoming, outgoing) => relay(upstream, incoming, outgoing));
    await new Promise((resolve, reject) => {
      server.once('error', reject);
      server.listen(0, '127.0.0.1', resolve);
    });
    origin = `https://localhost:${server.address().port}`;
  }
  const agent = new Agent({ ca: cert, keepAlive: true });

  async function request(path, { form, bearer, method } = {}) {
    requireProof(path.startsWith('/') && new URL(path, origin).origin === origin,
      'refused request outside the fixture');
    const body = form ? new URLSearchParams(form).toString() : undefined;
    const headers = {};
    if (body) {
      headers['Content-Type'] = 'application/x-www-form-urlencoded';
      headers['Content-Length'] = Buffer.byteLength(body);
    }
    if (bearer) headers.Authorization = `Bearer ${bearer}`;
    const options = appOrigin ? {
      hostname: upstream, servername: new URL(origin).hostname,
    } : {};
    if (appOrigin) headers.Host = new URL(origin).host;
    return await new Promise((resolve, reject) => {
      const req = httpsRequest(origin + path, {
        ...options, agent, family: 4, method: method ?? (form ? 'POST' : 'GET'), headers,
      },
        async res => {
          try {
            const chunks = [];
            for await (const chunk of res) chunks.push(chunk);
            const raw = Buffer.concat(chunks).toString();
            const contentType = res.headers['content-type'];
            const json = contentType?.startsWith('application/json') && raw ? JSON.parse(raw) : undefined;
            resolve({
              status: res.statusCode, contentType, raw, json,
              sessionCookie: (res.headers['set-cookie'] ?? []).some(value => value.startsWith(sessionCookie + '=')),
            });
          } catch (error) {
            reject(error);
          }
        });
      req.setTimeout(12_000, () => req.destroy());
      req.on('error', reject);
      req.end(body);
    });
  }

  async function fixture(op, args = {}) {
    const argv = [
      'compose', '--env-file', '/dev/null', '--file', 'compose.yaml',
      ...walkFiles,
      '--project-name', project,
      'exec', '-T', '-e', 'APPROVAL_FIXTURE_REQUEST', 'worker',
      'ak', 'shell', '-c', "exec(open('/proof/fixture.py').read())",
    ];
    let result;
    try {
      result = await exec('docker', argv, {
        env: { ...process.env, APPROVAL_FIXTURE_REQUEST: JSON.stringify({ op, args }) },
        timeout: 35_000,
      });
    } catch {
      throw new ProofFailure(`worker operation ${op} failed to execute`);
    }
    const lines = result.stdout.split('\n').filter(line => line.startsWith('APPROVAL_FIXTURE '));
    requireProof(lines.length === 1, `worker operation ${op} returned no fixture result`);
    const output = JSON.parse(lines[0].slice('APPROVAL_FIXTURE '.length));
    if (output.failure) {
      const kind = /^[A-Za-z]+(?:Error|Exception|Exist)$/.test(output.failure) ? output.failure : 'unknown error';
      throw new ProofFailure(`worker operation ${op} failed (${kind})`);
    }
    return output;
  }

  try {
    await waitFor(async () => {
      try {
        return (await request('/-/health/ready/')).status === 200;
      } catch {
        return false;
      }
    }, 'Authentik HTTP readiness', 140_000, 2_000);
    const setup = await waitFor(async () => {
      const result = await fixture('setup', { origin, app_origin: appOrigin, approval_slug: approvalSlug });
      return result.waiting ? null : result;
    }, 'the upstream default flows and scopes', 140_000, 4_000);
    console.log('PASS synthetic fixture initialized with default browser-duration sign-in');
    await run({ origin, request, fixture, setup });
  } finally {
    agent.destroy();
    if (server) {
      server.closeAllConnections();
      await new Promise(resolve => server.close(resolve));
    }
  }
}

export async function withBrowser(origin, run) {
  const browser = await browserStep('start runner Chrome', () => chromium.launch({ channel: 'chrome' }));
  try {
    const context = await browser.newContext({ baseURL: origin, ignoreHTTPSErrors: true, serviceWorkers: 'block' });
    await context.route('**/*', route =>
      new URL(route.request().url()).origin === origin ? route.continue() : route.abort());
    const page = await context.newPage();
    page.setDefaultTimeout(15_000);
    return await run(page);
  } finally {
    await browser.close();
  }
}

export function attempt(origin, client) {
  const verifier = secret();
  const state = secret();
  const redirect = origin + '/proof/callback/' + client;
  const url = origin + authorizePath + '?' + new URLSearchParams({
    client_id: client, redirect_uri: redirect, response_type: 'code', state,
    scope: client === 'approval' ? 'openid profile offline_access' : 'openid profile',
    code_challenge: createHash('sha256').update(verifier).digest('base64url'), code_challenge_method: 'S256',
  });
  return { client, url, redirect, state, verifier };
}

const identify = page => page.locator('ak-stage-identification');
const usernameField = page => identify(page).locator('input[name="uidField"]');
const passwordField = page => page.locator('ak-stage-password input[type="password"]');
const callbackURL = redirect => url => url.origin + url.pathname === redirect;

export async function enterPassword(page, user, password) {
  const passwordStage = page.locator('ak-stage-password');
  const passwordInput = passwordField(page);
  const first = await browserStep('wait for the default Authentik sign-in', async () => {
    const screen = await Promise.race([
      usernameField(page).waitFor({ state: 'visible' }).then(() => 'identify'),
      passwordInput.waitFor({ state: 'visible' }).then(() => 'password'),
    ]);
    requireProof(new URL(page.url()).pathname === '/if/flow/default-authentication-flow/',
      'sign-in prompt was outside the default authentication flow');
    return screen;
  });
  if (first === 'identify') {
    await browserStep('submit username', async () => {
      await usernameField(page).fill(`proof-${user}`);
      await identify(page).locator('button[type="submit"]').click();
    });
  }
  await browserStep('submit password', async () => {
    await passwordInput.fill(password);
    await passwordStage.locator('button[type="submit"]').click();
  });
}

export async function authorize(page, flow, {
  user, password, observePrompt = false, opened = false, label = 'observe the Authentik authorization flow',
} = {}) {
  if (!opened) await browserStep('open Authentik authorization', () => page.goto(flow.url));
  if (user) await enterPassword(page, user, password);

  const next = await browserStep(label, async () => {
    const consent = page.locator('ak-stage-consent button[type="submit"]');
    const screens = [
      consent.waitFor({ state: 'visible' }).then(() => 'consent'),
      page.waitForURL(callbackURL(flow.redirect)).then(() => 'callback'),
    ];
    if (observePrompt) {
      screens.push(usernameField(page).or(passwordField(page)).first().waitFor({ state: 'visible' }).then(() => 'login'));
    }
    const screen = await Promise.race(screens);
    if (screen === 'consent') {
      await consent.click();
      await page.waitForURL(callbackURL(flow.redirect));
    }
    return screen;
  });
  if (next === 'login') {
    requireProof(new URL(page.url()).pathname === '/if/flow/default-authentication-flow/',
      'sign-in prompt was outside the default authentication flow');
    return null;
  }
  const params = new URL(page.url()).searchParams;
  requireProof(params.get('state') === flow.state && params.has('code') && !params.has('error'),
    'callback lacked a code or the original state');
  return params.get('code');
}

export async function signedIn(page, username) {
  const status = await page.evaluate(async username => {
    const response = await fetch('/api/v3/core/users/me/');
    if (response.status !== 200) return response.status;
    const data = await response.json();
    return data.user?.username === `proof-${username}` ? 200 : 0;
  }, username);
  requireProof([0, 200, 401, 403].includes(status), 'current-user API returned an unexpected response');
  return status === 200;
}

export async function sessionCookieIsTransient(page) {
  const cookies = await page.context().cookies();
  const cookie = cookies.find(item => item.name === sessionCookie);
  return cookie?.expires === -1;
}

export async function browserLogout(page) {
  await browserStep('complete the Authentik browser logout flow', async () => {
    const query = new URLSearchParams({ next: '/proof/logged-out' });
    const flow = new URL('/if/flow/default-invalidation-flow/?' + query, page.url());
    const shell = await page.request.get(flow.href, { maxRedirects: 0 });
    requireProof(shell.status() === 200, `logout interface returned HTTP ${shell.status()}`);
    // Use Chrome's cookie jar and the same executor request the flow shell makes.
    const executor = '/api/v3/flows/executor/default-invalidation-flow/?' +
      new URLSearchParams({ query: query.toString() });
    const response = await page.request.get(executor, {
      headers: { Referer: flow.href }, maxRedirects: 0,
    });
    requireProof(response.status() === 200, `logout executor returned HTTP ${response.status()}`);
    const result = await response.json();
    requireProof(result.component === 'xak-flow-redirect', 'logout did not complete the invalidation flow');
  });
}
