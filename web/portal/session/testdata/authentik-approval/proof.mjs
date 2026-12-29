import { setTimeout as sleep } from 'node:timers/promises';
import {
  attempt, authorize, browserLogout, browserStep, describe, issued, observedGrant, ProofFailure, requireProof,
  secret, sessionCookieIsTransient, signedIn, withBrowser, withFixture,
} from './harness.mjs';

const tokenPath = '/application/o/token/';
const infoPath = '/application/o/userinfo/';
const revokePath = '/application/o/revoke/';
const approvalGroup = 'approval-operators';
const day = 86_400_000;

function userInfoObservation(response) {
  requireProof(response.status === 200 || (response.status >= 400 && response.status < 500),
    'UserInfo returned an unexpected response');
  if (response.status === 200) {
    requireProof(typeof response.json?.sub === 'string', 'UserInfo response lacked a subject');
  }
  return describe(response);
}

function groupObservation(response) {
  const status = userInfoObservation(response);
  if (response.status !== 200) return status;
  const groups = response.json.groups;
  if (groups === undefined) return `${status}, groups claim omitted`;
  requireProof(Array.isArray(groups), 'UserInfo groups claim was not an array');
  if (!groups.length) return `${status}, groups=[]`;
  if (groups.length === 1 && groups[0] === approvalGroup) {
    return `${status}, groups=["approval-operators"]`;
  }
  return `${status}, groups included a group outside the fixture allowlist`;
}

function revokeObservation(response) {
  requireProof(response.status === 200 || (response.status >= 400 && response.status < 500),
    'revoke endpoint returned an unexpected response');
  const body = response.raw === '{}' ? '{}' : response.raw === '' ? 'empty' : 'nonempty';
  const type = response.contentType === 'application/json' ? 'application/json' : 'other or absent';
  return `${describe(response)}, Content-Type ${type}, body ${body}`;
}

function refreshField(response, previous) {
  if (response.status !== 200) return '';
  const value = response.json.refresh_token;
  if (value === undefined) return ', refresh_token omitted';
  requireProof(typeof value === 'string', 'refresh_token was not a string');
  return value === previous ? ', same refresh_token returned' : ', new refresh_token returned';
}

async function run({ origin, request, fixture, setup }) {
  function form(path, client, data, clientSecret = setup.clients[client]) {
    return request(path, { form: { client_id: client, client_secret: clientSecret, ...data } });
  }
  function refresh(token, client = 'approval', clientSecret = setup.clients[client]) {
    return form(tokenPath, client, { grant_type: 'refresh_token', refresh_token: token }, clientSecret);
  }
  function exchange(flow, code, client = flow.client, verifier = flow.verifier) {
    return form(tokenPath, client, {
      grant_type: 'authorization_code', code, code_verifier: verifier, redirect_uri: flow.redirect,
    });
  }
  const userInfo = token => request(infoPath, { bearer: token });
  const sessions = async user => (await fixture('sessions', { user })).sessions;

  async function deleteSession(user) {
    const rows = await sessions(user);
    requireProof(rows.length === 1, 'expected exactly one authenticated session before deletion');
    const response = await request(`/api/v3/core/authenticated_sessions/${rows[0][0]}/`, {
      bearer: setup.admin, method: 'DELETE',
    });
    requireProof(response.status === 204, `admin session deletion returned HTTP ${response.status}`);
    requireProof((await sessions(user)).length === 0, 'administrator did not remove the session');
  }

  async function authorizeUser(page, user, client = 'approval') {
    const flow = attempt(origin, client);
    const code = await authorize(page, flow, { user, password: setup.password });
    requireProof(await signedIn(page, user), 'browser did not have the expected Authentik login');
    requireProof(await sessionCookieIsTransient(page), 'Authentik did not set a browser-session cookie');
    return { flow, code };
  }

  async function signIn(page, user) {
    const { flow, code } = await authorizeUser(page, user);
    return issued(await exchange(flow, code), { refresh: true });
  }

  const fresh = user => withBrowser(origin, page => signIn(page, user));
  const observe = async grant => observedGrant(await refresh(grant.refresh_token));
  let failures = 0;
  async function record(label, check) {
    try {
      const outcome = await check();
      console.log(`${label} — ${outcome ?? 'PASS'}`);
    } catch (error) {
      failures++;
      const problem = error instanceof ProofFailure ? error.message : 'unexpected fixture or browser error';
      console.log(`${label} — FAIL: ${problem}`);
    }
  }

  await record('Control · S256 code rejects a wrong verifier', async () => {
    await withBrowser(origin, async page => {
      const { flow, code } = await authorizeUser(page, 'binding');
      const refusal = await exchange(flow, code, 'approval', secret());
      requireProof(refusal.status === 400 && !refusal.json?.access_token,
        'the wrong verifier was not refused');
    });
  });

  await record('1a · Refresh after closing Chrome', async () => {
    const grant = await fresh('close');
    const code = await withBrowser(origin, page =>
      authorize(page, attempt(origin, 'approval'), { observePrompt: true }));
    requireProof(code === null, 'the new browser already had a login');
    const rows = await sessions('close');
    return `new browser asked for sign-in; ${rows.length} server-side authenticated row(s) remained; refresh ${await observe(grant)}`;
  });

  await record('1b · Refresh after Authentik browser logout', () => withBrowser(origin, async page => {
    const grant = await signIn(page, 'logout');
    await browserLogout(page);
    requireProof(!(await signedIn(page, 'logout')), 'logout left the browser signed in');
    requireProof((await sessions('logout')).length === 0, 'logout did not remove the authenticated session');
    return `browser signed out, zero authenticated rows; refresh ${await observe(grant)}`;
  }));

  await record('1c · Refresh after admin deletes the browser session', () => withBrowser(origin, async page => {
    const grant = await signIn(page, 'delete');
    await deleteSession('delete');
    requireProof(!(await signedIn(page, 'delete')), 'browser retained login after admin deletion');
    return `admin DELETE HTTP 204, browser signed out, zero authenticated rows; refresh ${await observe(grant)}`;
  }));

  await record('2 · Other sign-in and browser sessions during cookie-free approval refresh', () =>
    withBrowser(origin, async page => {
      const grant = await signIn(page, 'separation');
      const other = attempt(origin, 'other');
      const otherGrant = issued(await exchange(other, await authorize(page, other)));
      requireProof(otherGrant.refresh_token === undefined, 'other unexpectedly received a refresh token');

      const liveBefore = await sessions('separation');
      requireProof(liveBefore.length === 1, 'expected exactly one live browser session');
      const liveRefresh = await refresh(grant.refresh_token);
      const liveAfter = await sessions('separation');
      const extended = JSON.stringify(liveBefore) !== JSON.stringify(liveAfter);

      await deleteSession('separation');
      const afterDelete = await refresh(grant.refresh_token);
      const newSessions = (await sessions('separation')).length;
      const after = attempt(origin, 'other');
      const code = await authorize(page, after, { observePrompt: true });
      const browserResult = code === null ? 'asked for sign-in' : observedGrant(await exchange(after, code));
      return `other used SSO before deletion and afterward ${browserResult}; live refresh ${observedGrant(liveRefresh)}, session identity and expiry ${extended ? 'changed' : 'unchanged'}; refresh after deletion ${observedGrant(afterDelete)}, ${newSessions} authenticated row(s); session Set-Cookie on live/deleted refresh ${liveRefresh.sessionCookie}/${afterDelete.sessionCookie}`;
    }));

  await record('3a · One-second threshold with a 30-day grant', async () => {
    const beforeSignIn = Date.now();
    const grant = await fresh('lifetime');
    const afterSignIn = Date.now();
    const { expiries: original } = await fixture('expiry', { user: 'lifetime' });
    requireProof(original.length === 1 && original[0] >= beforeSignIn + 30 * day &&
      original[0] <= afterSignIn + 30 * day, 'initial refresh token did not have a 30-day expiry');
    const response = await refresh(grant.refresh_token);
    const replay = await refresh(grant.refresh_token);
    const { expiries: current } = await fixture('expiry', { user: 'lifetime' });
    const fixed = JSON.stringify(original) === JSON.stringify(current);
    return `refresh ${observedGrant(response)}${refreshField(response, grant.refresh_token)}; original reuse ${observedGrant(replay)}; original 30-day expiry ${fixed ? 'unchanged' : 'changed'}`;
  });

  await record('3b · One-second threshold at expiry and in the final second', async () => {
    await fixture('lifetime', { validity: 'seconds=18', threshold: 'seconds=1' });
    try {
      const boundary = await fresh('boundary');
      const { expiries: [edge] } = await fixture('expiry', { user: 'boundary' });
      const early = await refresh(boundary.refresh_token);
      const headroom = edge - Date.now();
      requireProof(headroom > 1_000, 'the boundary setup exhausted its time before the one-second window');
      await sleep(headroom - 750);
      const remaining = edge - Date.now();
      requireProof(remaining > 0 && remaining < 1_000, 'missed the dispatch window for the final-second refresh');
      const inside = await refresh(boundary.refresh_token);
      const { expiries: renewed } = await fixture('expiry', { user: 'boundary' });
      const expiry = await fresh('expiry');
      const { expiries: [end] } = await fixture('expiry', { user: 'expiry' });
      requireProof(Number.isFinite(end), 'missing expiry for the independent short-lived grant');
      await sleep(Math.max(0, end + 150 - Date.now()));
      const expired = await refresh(expiry.refresh_token);
      return `before the window ${observedGrant(early)}${refreshField(early, boundary.refresh_token)}; in the final second ${observedGrant(inside)}${refreshField(inside, boundary.refresh_token)}, expiry ${renewed.some(value => value > edge) ? 'moved later' : 'did not move later'}; separate grant after its scheduled end ${observedGrant(expired)}`;
    } finally {
      await fixture('lifetime', { validity: 'days=30', threshold: 'seconds=1' });
    }
  });

  await record('3c · Zero threshold and replay of the old refresh token', async () => {
    await fixture('lifetime', { validity: 'days=30', threshold: 'seconds=0' });
    try {
      const grant = await fresh('rotate');
      const next = await refresh(grant.refresh_token);
      const replay = await refresh(grant.refresh_token);
      const current = next.json?.refresh_token ? observedGrant(await refresh(next.json.refresh_token))
        : 'no replacement supplied';
      return `first use ${observedGrant(next)}${refreshField(next, grant.refresh_token)}; old token ${observedGrant(replay)}; replacement after replay ${current}`;
    } finally {
      await fixture('lifetime', { validity: 'days=30', threshold: 'seconds=1' });
    }
  });

  await record('4 · UserInfo immediately after removing the approval group', async () => {
    const grant = await fresh('group');
    const before = await userInfo(grant.access_token);
    requireProof(groupObservation(before) === 'HTTP 200, groups=["approval-operators"]',
      'initial UserInfo did not show exactly the fixture approval group');
    requireProof((await fixture('remove-group', { user: 'group' })).removed, 'group removal failed');

    const old = await userInfo(grant.access_token);
    const next = await refresh(grant.refresh_token);
    const current = next.status === 200 ? groupObservation(await userInfo(issued(next).access_token))
      : 'no refreshed access token';
    return `before removal ${groupObservation(before)}; next UserInfo with old access ${groupObservation(old)}; refresh ${observedGrant(next)}; UserInfo with new access ${current}`;
  });

  await record('5 · Revoke and unknown-token response', async () => {
    const grant = await fresh('revoke');
    await sleep(1_050);
    const second = issued(await refresh(grant.refresh_token));
    requireProof(grant.access_token !== second.access_token, 'expected two distinct access tokens');
    for (const token of [grant.access_token, second.access_token]) {
      requireProof((await userInfo(token)).status === 200, 'access token failed before revocation');
    }
    const response = await form(revokePath, 'approval', {
      token: second.refresh_token ?? grant.refresh_token, token_type_hint: 'refresh_token',
    });
    const unknown = await form(revokePath, 'approval', {
      token: secret(), token_type_hint: 'refresh_token',
    });
    const after = await refresh(second.refresh_token ?? grant.refresh_token);
    const firstAccess = await userInfo(grant.access_token);
    const secondAccess = await userInfo(second.access_token);
    const same = response.status === unknown.status && response.contentType === unknown.contentType &&
      response.raw === unknown.raw;
    return `known token ${revokeObservation(response)}; unknown token ${revokeObservation(unknown)}; status, content type and body ${same ? 'identical' : 'differ'}; revoked refresh ${observedGrant(after)}; UserInfo with already-issued original/refreshed access ${userInfoObservation(firstAccess)}/${userInfoObservation(secondAccess)}`;
  });

  await record('6 · Disable and re-enable the account with old tokens', async () => {
    const grant = await fresh('disable');
    requireProof((await userInfo(grant.access_token)).status === 200, 'access was invalid before disable');
    const before = await refresh(grant.refresh_token);
    const latest = issued(before);
    const token = latest.refresh_token ?? grant.refresh_token;

    requireProof((await fixture('set-active', { user: 'disable', active: false })).active === false,
      'account did not become disabled');
    const disabledAccess = await userInfo(latest.access_token);
    const disabledRefresh = await refresh(token);
    requireProof((await fixture('set-active', { user: 'disable', active: true })).active === true,
      'account did not become enabled');
    const enabledAccess = await userInfo(latest.access_token);
    const enabledRefresh = await refresh(token);
    return `while disabled, UserInfo ${userInfoObservation(disabledAccess)} and refresh ${observedGrant(disabledRefresh)}; after re-enable with the same tokens, UserInfo ${userInfoObservation(enabledAccess)} and refresh ${observedGrant(enabledRefresh)}`;
  });

  await record('7 · Cross-application refresh and client binding', () => withBrowser(origin, async page => {
    const grant = await signIn(page, 'binding');
    const crossRefresh = await refresh(grant.refresh_token, 'other');
    const crossSecret = await refresh(grant.refresh_token, 'other', setup.clients.approval);
    const other = attempt(origin, 'other');
    const code = await authorize(page, other);
    const crossCode = await exchange(other, code, 'approval');
    let otherControl = 'other code already redeemed';
    if (crossCode.status !== 200) {
      const result = await exchange(other, code);
      otherControl = observedGrant(result);
    }
    const approvalControl = await refresh(grant.refresh_token);
    return `approval refresh with other credentials ${observedGrant(crossRefresh)}; with other client ID and approval secret ${observedGrant(crossSecret)}; other authorization code with approval credentials ${observedGrant(crossCode)}; other credentials for own code ${otherControl}; approval credentials for own refresh ${observedGrant(approvalControl)}`;
  }));

  await record('8 · Approval-only Authentik passkey flow and shared SSO', () =>
    withBrowser(origin, async page => {
      const before = await fixture('default-flow');
      await fixture('passkey-enrollment');
      await signIn(page, 'passkey');

      await browserStep('enroll a resident passkey in the virtual authenticator', async () => {
        const cdp = await page.context().newCDPSession(page);
        await cdp.send('WebAuthn.enable');
        await cdp.send('WebAuthn.addVirtualAuthenticator', { options: {
          protocol: 'ctap2', transport: 'internal', hasResidentKey: true,
          hasUserVerification: true, isUserVerified: true, automaticPresenceSimulation: true,
        } });
        await page.goto(origin + '/if/flow/approval-fixture-enroll/?next=%2Fproof%2Fenrolled',
          { waitUntil: 'commit' });
        await page.waitForURL(url => url.pathname === '/proof/enrolled');
      });
      requireProof((await fixture('passkey-device', { user: 'passkey' })).devices === 1,
        'Authentik did not store the enrolled passkey');
      await browserLogout(page);
      requireProof((await sessions('passkey')).length === 0, 'enrollment left a browser session');
      await page.context().clearCookies();

      await fixture('passkey-approval');
      const after = await fixture('default-flow');
      requireProof(after.approval === 'approval-fixture-passkey', 'approval did not select the passkey flow');
      const defaultUnchanged = JSON.stringify({ ...after, approval: before.approval }) === JSON.stringify(before);
      const anonymousOther = await authorize(page, attempt(origin, 'other'), { observePrompt: true });
      requireProof(anonymousOther === null, 'other signed in before the passkey ceremony');

      const flow = attempt(origin, 'approval');
      const executor = '/api/v3/flows/executor/approval-fixture-passkey/';
      const [challenge, assertion] = await browserStep('complete the approval-only WebAuthn challenge', () =>
        Promise.all([
          page.waitForResponse(response => new URL(response.url()).pathname === executor &&
            response.request().method() === 'GET' && response.status() === 200),
          page.waitForRequest(request => new URL(request.url()).pathname === executor &&
            request.method() === 'POST' && Boolean(request.postDataJSON()?.webauthn)),
          page.goto(flow.url, { waitUntil: 'commit' }),
        ]));
      const options = (await challenge.json()).device_challenges?.[0]?.challenge;
      const data = assertion.postDataJSON().webauthn.response.authenticatorData;
      const uv = Boolean(Buffer.from(data, 'base64url')[32] & 0x04);
      requireProof(options?.userVerification === 'required' && uv,
        'the challenge or assertion did not show required user verification');
      const code = await authorize(page, flow, { opened: true });
      const result = await exchange(flow, code);
      issued(result, { refresh: true });
      requireProof(await signedIn(page, 'passkey'), 'passkey did not create the expected Authentik login');

      const other = attempt(origin, 'other');
      const otherCode = await authorize(page, other, { observePrompt: true });
      const otherResult = otherCode === null ? 'asked for sign-in'
        : `opened without sign-in (${observedGrant(await exchange(other, otherCode))})`;
      return `approval signed in without a password (${describe(result)}, WebAuthn required and reported user verification); default flow ${defaultUnchanged ? 'unchanged' : 'changed'}; other ${otherResult} in that browser`;
    }));

  requireProof(failures === 0, `${failures} case(s) lacked interpretable evidence`);
}

try {
  await withFixture(...process.argv.slice(2), run);
} catch (error) {
  console.error('FAIL approval proof — ' +
    (error instanceof ProofFailure ? error.message : 'unexpected startup or fixture error'));
  process.exitCode = 1;
}
