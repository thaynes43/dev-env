import { setTimeout as sleep } from 'node:timers/promises';
import {
  attempt, authorize, browserLogout, browserStep, issued, ProofFailure, refusedGrant, requireProof,
  secret, sessionCookieIsTransient, signedIn, withBrowser, withFixture,
} from './harness.mjs';

const tokenPath = '/application/o/token/';
const infoPath = '/application/o/userinfo/';
const revokePath = '/application/o/revoke/';
const approvalGroup = 'approval-operators';
const day = 86_400_000;

function expectUserInfo(response, status = 200, groups) {
  requireProof(response.status === status, `UserInfo expected HTTP ${status}, got HTTP ${response.status}`);
  if (status === 200) {
    requireProof(typeof response.json?.sub === 'string' && response.json.sub.length > 0,
      'UserInfo response lacked a subject');
  }
  if (groups) {
    requireProof(Array.isArray(response.json.groups) && JSON.stringify(response.json.groups) === JSON.stringify(groups),
      groups.length ? 'UserInfo did not contain exactly the fixture approval group' : 'UserInfo still had groups after removal');
  }
}

function withoutReplacement(response) {
  const grant = issued(response);
  requireProof(grant.refresh_token === undefined, 'expected the refresh token to be omitted');
  return grant;
}

function replacement(response, previous) {
  const grant = issued(response, { refresh: true });
  requireProof(grant.refresh_token !== previous, 'expected a replacement refresh token');
  return grant;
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
      refusedGrant(refusal);
    });
  });

  await record('1a · Refresh after closing Chrome', async () => {
    const grant = await fresh('close');
    const code = await withBrowser(origin, page =>
      authorize(page, attempt(origin, 'approval'), { observePrompt: true }));
    requireProof(code === null, 'the new browser already had a login');
    requireProof((await sessions('close')).length === 1, 'closing Chrome did not leave one server-side authenticated row');
    issued(await refresh(grant.refresh_token));
    return 'new browser asked for sign-in, one authenticated row remained, refresh HTTP 200';
  });

  await record('1b · Refresh after Authentik browser logout', () => withBrowser(origin, async page => {
    const grant = await signIn(page, 'logout');
    await browserLogout(page);
    requireProof(!(await signedIn(page, 'logout')), 'logout left the browser signed in');
    requireProof((await sessions('logout')).length === 0, 'logout did not remove the authenticated session');
    issued(await refresh(grant.refresh_token));
    return 'browser signed out, zero authenticated rows, refresh HTTP 200';
  }));

  await record('1c · Refresh after admin deletes the browser session', () => withBrowser(origin, async page => {
    const grant = await signIn(page, 'delete');
    await deleteSession('delete');
    requireProof(!(await signedIn(page, 'delete')), 'browser retained login after admin deletion');
    issued(await refresh(grant.refresh_token));
    return 'admin DELETE HTTP 204, browser signed out, zero authenticated rows, refresh HTTP 200';
  }));

  await record('2 · Other sign-in and browser sessions during cookie-free approval refresh', () =>
    withBrowser(origin, async page => {
      const grant = await signIn(page, 'separation');
      const other = attempt(origin, 'other');
      withoutReplacement(await exchange(other, await authorize(page, other)));

      const liveBefore = await sessions('separation');
      requireProof(liveBefore.length === 1, 'expected exactly one live browser session');
      const liveRefresh = await refresh(grant.refresh_token);
      issued(liveRefresh);
      requireProof(JSON.stringify(liveBefore) === JSON.stringify(await sessions('separation')),
        'cookie-free refresh changed the browser session or its expiry');

      await deleteSession('separation');
      const afterDelete = await refresh(grant.refresh_token);
      issued(afterDelete);
      requireProof((await sessions('separation')).length === 0, 'refresh after deletion created an Authentik session');
      const after = attempt(origin, 'other');
      const code = await authorize(page, after, { observePrompt: true });
      requireProof(code === null, 'other used SSO after the browser session was deleted');
      requireProof(!liveRefresh.sessionCookie && !afterDelete.sessionCookie, 'cookie-free refresh sent an Authentik session cookie');
      return 'both refreshes HTTP 200; browser session and expiry stayed fixed until deletion; then zero rows and other asked for sign-in';
    }));

  await record('3a · One-second threshold with a 30-day grant', async () => {
    const beforeSignIn = Date.now();
    const grant = await fresh('lifetime');
    const afterSignIn = Date.now();
    const { expiries: original } = await fixture('expiry', { user: 'lifetime' });
    requireProof(original.length === 1 && original[0] >= beforeSignIn + 30 * day &&
      original[0] <= afterSignIn + 30 * day, 'initial refresh token did not have a 30-day expiry');
    withoutReplacement(await refresh(grant.refresh_token));
    issued(await refresh(grant.refresh_token));
    const { expiries: current } = await fixture('expiry', { user: 'lifetime' });
    requireProof(JSON.stringify(original) === JSON.stringify(current), 'ordinary refresh changed the original 30-day expiry');
    return 'refresh HTTP 200 with no replacement, original reusable, 30-day expiry unchanged';
  });

  await record('3b · One-second threshold at expiry and in the final second', async () => {
    await fixture('lifetime', { validity: 'seconds=18', threshold: 'seconds=1' });
    try {
      const boundary = await fresh('boundary');
      const { expiries: [edge] } = await fixture('expiry', { user: 'boundary' });
      withoutReplacement(await refresh(boundary.refresh_token));
      const headroom = edge - Date.now();
      requireProof(headroom > 1_000, 'the boundary setup exhausted its time before the one-second window');
      await sleep(headroom - 750);
      const remaining = edge - Date.now();
      requireProof(remaining > 0 && remaining < 1_000, 'missed the dispatch window for the final-second refresh');
      replacement(await refresh(boundary.refresh_token), boundary.refresh_token);
      const { expiries: renewed } = await fixture('expiry', { user: 'boundary' });
      requireProof(renewed.some(value => value > edge), 'replacement in the final second did not move the expiry');
      const expiry = await fresh('expiry');
      const { expiries: [end] } = await fixture('expiry', { user: 'expiry' });
      requireProof(Number.isFinite(end), 'missing expiry for the independent short-lived grant');
      await sleep(Math.max(0, end + 150 - Date.now()));
      refusedGrant(await refresh(expiry.refresh_token), 'invalid_grant');
      return 'refresh omitted replacement before the window, rotated and moved expiry in the final second, and returned HTTP 400 invalid_grant after expiry';
    } finally {
      await fixture('lifetime', { validity: 'days=30', threshold: 'seconds=1' });
    }
  });

  await record('3c · Zero threshold and replay of the old refresh token', async () => {
    await fixture('lifetime', { validity: 'days=30', threshold: 'seconds=0' });
    try {
      const grant = await fresh('rotate');
      const next = replacement(await refresh(grant.refresh_token), grant.refresh_token);
      refusedGrant(await refresh(grant.refresh_token), 'invalid_grant');
      issued(await refresh(next.refresh_token));
      return 'first use rotated, old refresh returned HTTP 400 invalid_grant, replacement still worked';
    } finally {
      await fixture('lifetime', { validity: 'days=30', threshold: 'seconds=1' });
    }
  });

  await record('4 · UserInfo immediately after removing the approval group', async () => {
    const grant = await fresh('group');
    expectUserInfo(await userInfo(grant.access_token), 200, [approvalGroup]);
    requireProof((await fixture('remove-group', { user: 'group' })).removed, 'group removal failed');

    expectUserInfo(await userInfo(grant.access_token), 200, []);
    const next = issued(await refresh(grant.refresh_token));
    expectUserInfo(await userInfo(next.access_token), 200, []);
    return 'refresh still worked and UserInfo returned an empty group list with both old and new access';
  });

  await record('5 · Revoke and unknown-token response', async () => {
    const grant = await fresh('revoke');
    await sleep(1_050);
    const second = issued(await refresh(grant.refresh_token));
    requireProof(grant.access_token !== second.access_token, 'expected two distinct access tokens');
    for (const token of [grant.access_token, second.access_token]) {
      expectUserInfo(await userInfo(token));
    }
    const response = await form(revokePath, 'approval', {
      token: second.refresh_token ?? grant.refresh_token, token_type_hint: 'refresh_token',
    });
    const unknown = await form(revokePath, 'approval', {
      token: secret(), token_type_hint: 'refresh_token',
    });
    for (const result of [response, unknown]) {
      requireProof(result.status === 200 && result.contentType === 'application/json' && result.raw === '{}',
        'revocation response differed from HTTP 200 with an empty JSON object');
    }
    refusedGrant(await refresh(second.refresh_token ?? grant.refresh_token), 'invalid_grant');
    expectUserInfo(await userInfo(grant.access_token));
    expectUserInfo(await userInfo(second.access_token));
    return 'revocation returned HTTP 200 {} in both cases; revoked refresh failed, and both previously issued access tokens still worked';
  });

  await record('6 · Disable and re-enable the account with old tokens', async () => {
    const grant = await fresh('disable');
    expectUserInfo(await userInfo(grant.access_token));
    const latest = issued(await refresh(grant.refresh_token));
    const token = latest.refresh_token ?? grant.refresh_token;

    requireProof((await fixture('set-active', { user: 'disable', active: false })).active === false,
      'account did not become disabled');
    expectUserInfo(await userInfo(latest.access_token), 401);
    refusedGrant(await refresh(token), 'invalid_grant');
    requireProof((await fixture('set-active', { user: 'disable', active: true })).active === true,
      'account did not become enabled');
    expectUserInfo(await userInfo(latest.access_token), 401);
    refusedGrant(await refresh(token), 'invalid_grant');
    return 'UserInfo HTTP 401 and refresh HTTP 400 invalid_grant during disable and after re-enable';
  });

  await record('7 · Cross-application refresh and client binding', () => withBrowser(origin, async page => {
    const grant = await signIn(page, 'binding');
    refusedGrant(await refresh(grant.refresh_token, 'other'), 'invalid_grant');
    refusedGrant(await refresh(grant.refresh_token, 'other', setup.clients.approval), 'invalid_client');
    const other = attempt(origin, 'other');
    const code = await authorize(page, other);
    refusedGrant(await exchange(other, code, 'approval'), 'invalid_client');
    issued(await exchange(other, code));
    issued(await refresh(grant.refresh_token));
    return 'cross-client refresh, mismatched client secret and cross-client code failed; each client could use its own grant';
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
      requireProof(JSON.stringify({ ...after, approval: before.approval }) === JSON.stringify(before),
        'the default Authentik flow changed');
      const anonymousOther = await authorize(page, attempt(origin, 'other'), {
        observePrompt: true, label: 'check other before the passkey sign-in',
      });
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
      const code = await authorize(page, flow, { opened: true, label: 'complete approval consent or callback after WebAuthn' });
      issued(await exchange(flow, code), { refresh: true });
      requireProof(await signedIn(page, 'passkey'), 'passkey did not create the expected Authentik login');

      const other = attempt(origin, 'other');
      const otherCode = await authorize(page, other, { observePrompt: true, label: 'check other after the passkey sign-in' });
      requireProof(otherCode !== null, 'other did not get SSO after the approval-only Authentik passkey sign-in');
      issued(await exchange(other, otherCode));
      return 'approval signed in through WebAuthn with user verification; the default flow was unchanged and other opened through SSO';
    }));

  requireProof(failures === 0, `${failures} case(s) differed from the recorded results`);
}

try {
  await withFixture(...process.argv.slice(2), run);
} catch (error) {
  console.error('FAIL approval proof — ' +
    (error instanceof ProofFailure ? error.message : 'unexpected startup or fixture error'));
  process.exitCode = 1;
}
