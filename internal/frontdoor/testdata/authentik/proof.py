"""Exercise the real Authentik flows and JWTs against the built front door."""

from base64 import b64decode, b64encode, urlsafe_b64decode, urlsafe_b64encode
from contextlib import contextmanager, ExitStack
from datetime import datetime
from hashlib import sha256
import http.client
from http.cookiejar import CookieJar
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from ipaddress import IPv4Address
import json
import os
from pathlib import Path
from secrets import token_urlsafe
import shutil
import socket
import ssl
import subprocess
import sys
from threading import Thread
from time import monotonic, sleep, time
from urllib.error import HTTPError, URLError
from urllib.parse import parse_qs, urlencode, urljoin, urlsplit
from urllib.request import (
    build_opener, HTTPCookieProcessor, HTTPRedirectHandler, HTTPSHandler, ProxyHandler, Request,
)


CLIENT = "dev-env-duet"
RESOURCE = "https://dev-env-duet.haynesnetwork.com/mcp"
CALLBACK = "https://claude.ai/api/mcp/auth_callback"
OTHER_CALLBACK = CALLBACK + "/different"
METADATA = "/.well-known/oauth-protected-resource/mcp"
ISSUER_PATH = "/application/o/dev-env-duet/"
SCOPES = ["openid", CLIENT, "offline_access"]
OPERATOR_TOKEN = "fixture-operator-credential"
BROWSER_PASSWORD = "synthetic-browser-password"


class ProofFailure(Exception):
    pass


def require(condition, message):
    if not condition:
        raise ProofFailure(message)


def json_object(raw):
    document = json.loads(raw)
    require(isinstance(document, dict), "expected a JSON object")
    return document


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None


class Browser:
    def __init__(self, origin, context):
        self.origin = origin
        self.context = context
        self.cookies = CookieJar()
        self.opener = build_opener(
            ProxyHandler({}), NoRedirect(), HTTPCookieProcessor(self.cookies),
            HTTPSHandler(context=context),
        )

    def request(self, target, data=None, headers=None, *, method=None):
        url = urljoin(self.origin, target)
        parsed = urlsplit(url)
        require(f"{parsed.scheme}://{parsed.netloc}" == self.origin,
                "refused to contact an address outside the fixture")
        req = Request(url, data=data, headers=headers or {}, method=method)
        try:
            response = self.opener.open(req, timeout=10)
        except HTTPError as error:
            response = error
        with response:
            return response.status, response.headers, response.read()

    def follow_flow(self, response, username=None, before_consent=None):
        """Drive the documented flow executor, then capture the redirect without visiting it."""
        consents = 0
        executor = None
        referer = None
        for _ in range(20):
            status, headers, body = response
            if status in (302, 303):
                target = headers.get("Location")
            elif status == 200 and headers.get_content_type() == "application/json":
                challenge = json_object(body)
                component = challenge.get("component") if executor else None
                if component == "xak-flow-redirect":
                    target = challenge["to"]
                elif component is None:
                    return response, consents
                else:
                    answer = self.stage_answer(challenge, username)
                    if component == "ak-stage-consent":
                        consents += 1
                        if before_consent:
                            before_consent()
                    csrf = next((cookie.value for cookie in self.cookies
                                 if cookie.name == "authentik_csrf"), "")
                    response = self.request(executor, json.dumps(answer).encode(), {
                        "Content-Type": "application/json",
                        "Origin": self.origin,
                        "Referer": referer,
                        "X-Authentik-CSRF": csrf,
                    })
                    continue
            else:
                return response, consents

            url = urlsplit(urljoin(self.origin, target))
            callback = url._replace(query="", fragment="").geturl()
            if callback in (CALLBACK, OTHER_CALLBACK):
                return callback, parse_qs(url.query), consents
            if not url.path.startswith("/if/flow/"):
                if not url.path.startswith("/api/v3/flows/executor/"):
                    executor = None
                response = self.request(target)
                continue

            # Load the interface for its CSRF cookie, then execute the same
            # challenge API that the interface uses.
            interface_status, _, _ = self.request(target)
            require(interface_status == 200, f"flow interface returned HTTP {interface_status}")
            slug = url.path.removeprefix("/if/flow/").strip("/")
            require(slug in ("default-authentication-flow",
                             "default-provider-authorization-explicit-consent"),
                    "unexpected Authentik flow")
            executor = f"/api/v3/flows/executor/{slug}/?" + urlencode({"query": url.query})
            referer = url.geturl()
            response = self.request(executor)
        raise ProofFailure("too many Authentik redirects")

    @staticmethod
    def stage_answer(challenge, username):
        component = challenge["component"]
        if component == "ak-stage-identification":
            require(username is not None, "unexpected request to sign in again")
            answer = {"component": component, "uid_field": username}
            if challenge["password_fields"]:
                answer["password"] = BROWSER_PASSWORD
            return answer
        if component == "ak-stage-password":
            require(username is not None, "unexpected password prompt")
            return {"component": component, "password": BROWSER_PASSWORD}
        if component == "ak-stage-consent":
            return {"component": component, "token": challenge["token"]}
        raise ProofFailure("unexpected stage in Authentik flow")

    def login(self, username):
        start = "/if/flow/default-authentication-flow/?" + urlencode(
            {"next": "/api/v3/core/users/me/"}
        )
        # The root sign-in redirect is normally supplied by the authorize view.
        # Start the same default flow directly to prove each browser's identity
        # before testing the application's independent authorize-time policy.
        result, _ = self.follow_flow((302, {"Location": start}, b""), username)
        status, _, body = result
        require(status == 200, f"current user returned HTTP {status}")
        require(json_object(body)["user"]["username"] == username, "wrong signed-in fixture user")

    def impersonate(self, target_pk, target="duet-proof-owner", original="duet-proof-impersonator"):
        csrf = next((cookie.value for cookie in self.cookies if cookie.name == "authentik_csrf"), "")
        status, _, _ = self.request(
            f"/api/v3/core/users/{target_pk}/impersonate/", json.dumps({"reason": "proof"}).encode(),
            {"Content-Type": "application/json", "Origin": self.origin, "Referer": self.origin + "/",
             "X-Authentik-CSRF": csrf},
        )
        require(status == 204, f"impersonation returned HTTP {status}")
        status, _, body = self.request("/api/v3/core/users/me/")
        me = json_object(body)
        require(status == 200 and me["user"]["username"] == target
                and me.get("original", {}).get("username") == original,
                "the session does not impersonate the chosen user")

    def logout(self):
        slug = "default-invalidation-flow"
        query = urlencode({"next": "/if/user/"})
        interface = f"/if/flow/{slug}/?{query}"
        require(self.request(interface)[0] == 200, "could not open the Authentik logout flow")
        # Run the browser logout stage and check the redirect without following
        # it into the anonymous user's sign-in flow.
        executor = f"/api/v3/flows/executor/{slug}/?" + urlencode({"query": query})
        status, headers, body = self.request(executor, headers={"Referer": self.origin + interface})
        require(status == 200 and headers.get_content_type() == "application/json",
                f"logout flow executor returned HTTP {status}")
        require(json_object(body).get("component") == "xak-flow-redirect",
                "logout flow did not return its redirect")
        self.check_logged_out()

    def check_logged_out(self):
        status, _, body = self.request("/api/v3/core/users/me/")
        require(status in (401, 403) or (
            status == 200 and json_object(body)["user"]["username"] != "duet-proof-owner"
        ), "owner browser session remained signed in")


class QuietHandler(BaseHTTPRequestHandler):
    def log_message(self, *_):
        pass


def proxy_handler(upstream):
    class Proxy(QuietHandler):
        def do_GET(self):
            # Only relay the runner's fixture requests over the internal bridge.
            headers = {k: v for k, v in self.headers.items() if k.lower() != "connection"}
            headers["X-Forwarded-Proto"] = "https"
            conn = http.client.HTTPConnection(upstream, 9000, timeout=8)
            try:
                data = self.rfile.read(int(self.headers.get("Content-Length", 0)))
                conn.request(self.command, self.path, body=data, headers=headers)
                answer = conn.getresponse()
                body = answer.read()
                self.send_response_only(answer.status)
                for key, value in answer.getheaders():
                    if key.lower() not in ("connection", "transfer-encoding", "content-length"):
                        self.send_header(key, value)
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)
            except (OSError, http.client.HTTPException):
                self.send_error(502)
            finally:
                conn.close()

        do_POST = do_GET
        do_DELETE = do_GET

    return Proxy


class StubOperator(QuietHandler):
    def do_GET(self):
        if self.path != "/v1/sessions?mine=true" or self.headers.get("Authorization") != (
            "Bearer " + OPERATOR_TOKEN
        ):
            self.send_error(400)
            return
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(b'{"sessions":[]}')


@contextmanager
def tls_server(handler, scratch):
    with ThreadingHTTPServer(("127.0.0.1", 0), handler) as server:
        tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        tls.load_cert_chain(scratch / "tls.crt", scratch / "tls.key")
        server.socket = tls.wrap_socket(server.socket, server_side=True)
        thread = Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            yield f"https://127.0.0.1:{server.server_port}"
        finally:
            server.shutdown()
            thread.join()


def wait_for(check, label, timeout=120):
    deadline = monotonic() + timeout
    while monotonic() < deadline:
        try:
            value = check()
            if value:
                return value
        except (URLError, ConnectionError):
            pass
        sleep(2)
    raise ProofFailure(f"timed out waiting for {label}")


def worker(compose, mode):
    proc = subprocess.run(
        [*compose, "exec", "-T", "-e", f"PROOF_MODE={mode}", "worker", "ak", "shell", "-c",
         "exec(open('/proof/fixture.py').read())"],
        check=False, capture_output=True, text=True, timeout=45,
    )
    lines = [line.removeprefix("DUET_PROOF ") for line in proc.stdout.splitlines()
             if line.startswith("DUET_PROOF ")]
    require(proc.returncode == 0 and len(lines) == 1,
            f"worker fixture operation {mode} failed (exit {proc.returncode})")
    data = json_object(lines[0])
    if "failure" in data:
        raise ProofFailure(f"worker fixture operation {mode}: {data['failure']}")
    return data


def b64url(data):
    return urlsafe_b64encode(data).decode().rstrip("=")


def from_b64url(data):
    return urlsafe_b64decode(data + "=" * (-len(data) % 4))


def signed_claims(token, jwks, scratch):
    header, payload, signature = token.split(".")
    algorithms = json_object(from_b64url(header))
    require(algorithms["alg"] == "RS256", "expected an RS256 JWT")
    keys = [key for key in jwks["keys"] if key["kid"] == algorithms["kid"]]
    require(len(keys) == 1 and keys[0]["kty"] == "RSA", "JWT key missing from Authentik JWKS")
    public_key = subprocess.run(
        ["openssl", "x509", "-inform", "DER", "-pubkey", "-noout"],
        input=b64decode(keys[0]["x5c"][0]), capture_output=True, check=True,
    ).stdout
    key_file = scratch / "public.pem"
    sig_file = scratch / "signature.bin"
    key_file.write_bytes(public_key)
    sig_file.write_bytes(from_b64url(signature))
    verification = subprocess.run(
        ["openssl", "dgst", "-sha256", "-verify", key_file, "-signature", sig_file],
        input=f"{header}.{payload}".encode(), capture_output=True, check=False,
    )
    require(verification.returncode == 0, "JWT signature failed against Authentik JWKS")
    return json_object(from_b64url(payload))


@contextmanager
def frontdoor(binary, scratch, operator, issuer, subject):
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        port = sock.getsockname()[1]
    (scratch / "enabled").write_text("true\n")
    (scratch / "operator").write_text(OPERATOR_TOKEN)
    (scratch / "tracker").write_text("fixture-tracker-credential")
    stub = scratch / "opwork"
    shutil.copyfile(Path(__file__).resolve().parent.parent / "duet-opwork.sh", stub)
    stub.chmod(0o700)
    args = [
        binary, "--caller=claude-duet", f"--listen=127.0.0.1:{port}",
        f"--oauth-resource-url={RESOURCE}", f"--oauth-issuer={issuer}", f"--oauth-client-id={CLIENT}",
        f"--oauth-scope={CLIENT}", "--oauth-client-ranges=192.0.2.0/24",
        f"--oauth-subject-sha256={sha256(subject.encode()).hexdigest()}",
        f"--oauth-jwks-file={scratch / 'jwks.json'}", f"--enabled-file={scratch / 'enabled'}",
        f"--operator-token-file={scratch / 'operator'}", f"--tracker-token-file={scratch / 'tracker'}",
        f"--api-url={operator}", f"--ca-file={scratch / 'tls.crt'}", f"--opwork={stub}",
    ]
    with open(scratch / "frontdoor.log", "ab") as door_log, subprocess.Popen(
        args, env={"PATH": os.defpath, "XDG_RUNTIME_DIR": str(scratch)},
        stdin=subprocess.DEVNULL, stdout=door_log, stderr=door_log,
    ) as proc:
        mcp = Browser(f"http://127.0.0.1:{port}", None)

        def ready():
            require(proc.poll() is None, f"front-door binary exited at startup ({proc.returncode})")
            return mcp.request(METADATA)[0] == 200

        try:
            wait_for(ready, "the front-door binary", timeout=10)
            yield mcp
        finally:
            if proc.poll() is None:
                proc.terminate()
                try:
                    proc.wait(timeout=6)
                except subprocess.TimeoutExpired:
                    proc.kill()


class SignIn:
    def __init__(self, issuer, owner, second, setup, discovery):
        self.issuer = issuer
        self.owner = owner
        self.second = second
        self.client = Browser(owner.origin, owner.context)
        self.client_secret = setup["client_secret"]
        self.subject = setup["subject"]
        self.authorize_url = discovery["authorization_endpoint"]
        self.token_url = discovery["token_endpoint"]
        self.verifier = token_urlsafe(48)
        self.challenge = b64url(sha256(self.verifier.encode()).digest())
        # Every credential Authentik gave out, by kind, and when each stopped working.
        self.issued = {
            self.client_secret: "client secret",
            b64encode(f"{CLIENT}:{self.client_secret}".encode()).decode(): "client secret as Basic",
            self.verifier: "PKCE verifier",
            BROWSER_PASSWORD: "browser password",
        }
        self.dead = {}
        self.of_others = set()

    def authorization(self, browser, method="S256", redirect=CALLBACK):
        state = "state +%/" + token_urlsafe(16)
        nonce = token_urlsafe(24)
        params = {
            "client_id": CLIENT, "response_type": "code", "scope": " ".join(SCOPES),
            "redirect_uri": redirect, "resource": RESOURCE, "state": state, "nonce": nonce,
        }
        if method is not None:
            params["code_challenge_method"] = method
            params["code_challenge"] = self.challenge if method == "S256" else token_urlsafe(48)
        response = browser.request(self.authorize_url + "?" + urlencode(params))
        return response, state, nonce

    def code(self, expected_consents=None):
        response, state, nonce = self.authorization(self.owner)
        result = self.owner.follow_flow(response)
        require(len(result) == 3 and result[0] == CALLBACK, "expected an authorization code callback")
        _, params, consents = result
        require("error" not in params and len(params.get("code", [])) == 1, "no authorization code")
        require(params.get("state") == [state], "state changed at the callback")
        if expected_consents is not None:
            require(consents == expected_consents, "sign-in showed an unexpected number of consent prompts")
        self.issued[params["code"][0]] = "code"
        return params["code"][0], nonce

    def denied(self, browser, method, redirect=CALLBACK):
        (status, headers, body), _, _ = self.authorization(browser, method, redirect)
        if redirect == CALLBACK:
            require(status == 200 and headers.get_content_type() == "text/html"
                    and b"Permission denied" in body and b"Request has been denied." in body
                    and "Location" not in headers,
                    f"expected Authentik's access-denied page, got HTTP {status}")
        else:
            require(status == 400 and b"Redirect URI Error" in body and "Location" not in headers,
                    f"expected Authentik's redirect-URI error, got HTTP {status}")

    def token(self, params, secret=None, error=None, *, observe_invalid_grant=False, basic=False):
        secret = self.client_secret if secret is None else secret
        form, headers = dict(params), {"Content-Type": "application/x-www-form-urlencoded"}
        if basic:
            headers["Authorization"] = "Basic " + b64encode(f"{CLIENT}:{secret}".encode()).decode()
        else:
            form |= {"client_id": CLIENT, "client_secret": secret}
        status, _, raw = self.client.request(self.token_url, urlencode(form).encode(), headers)
        if observe_invalid_grant and status == 400:
            error = "invalid_grant"
        if status != (400 if error else 200):
            outcome = json_object(raw).get("error") if status == 400 else None
            reason = f" ({outcome})" if outcome in (
                "invalid_grant", "invalid_client", "invalid_request", "invalid_scope",
            ) else ""
            raise ProofFailure(f"token endpoint returned HTTP {status}{reason}")
        result = json_object(raw)
        if error:
            require(result.get("error") == error, f"expected OAuth error {error}")
            require(not ({"access_token", "refresh_token", "id_token"} & result.keys()),
                    "OAuth error response contained a token")
            if observe_invalid_grant:
                return None
        else:
            require(result.get("token_type") == "Bearer", "expected a Bearer token response")
            require(set(result.get("scope", "").split()) == set(SCOPES), "token response scope changed")
            require(result.get("expires_in") == 300, "expected the configured five-minute access token")
            require(all(isinstance(result.get(key), str) and result[key]
                        for key in ("access_token", "refresh_token", "id_token")),
                    "token response is missing an access, refresh, or ID token")
            self.issued |= {result[key]: key for key in ("access_token", "refresh_token", "id_token")}
            if json_object(from_b64url(result["access_token"].split(".")[1]))["sub"] != self.subject:
                self.of_others.add(result["refresh_token"])
            for key in ("code", "refresh_token"):
                if key in params:
                    # Only from the answer on: Authentik ends it somewhere in the request.
                    self.dead.setdefault(params[key], time())
        return result

    def owner_disabled(self, result):
        # Authentik deletes the account's sessions, codes and refresh tokens, and no one else's.
        require(result == {"active": False, "grants": 0}, "the disabled owner is active or kept a grant")
        for value, kind in self.issued.items():
            if kind in ("code", "refresh_token") and value not in self.of_others:
                self.dead.setdefault(value, time())

    def exchange(self, code, *, verifier=None, redirect=CALLBACK, secret=None, error=None):
        return self.token({
            "grant_type": "authorization_code", "code": code, "redirect_uri": redirect,
            "code_verifier": self.verifier if verifier is None else verifier,
        }, secret, error)

    def refresh(self, token, *, secret=None, error=None, observe_invalid_grant=False, basic=False):
        return self.token({"grant_type": "refresh_token", "refresh_token": token}, secret, error,
                          observe_invalid_grant=observe_invalid_grant, basic=basic)


def mcp_call(mcp, token=None, tool="backlog_find"):
    headers = {
        "Accept": "application/json, text/event-stream", "Content-Type": "application/json",
        "Cf-Connecting-Ip": "192.0.2.20", "Mcp-Protocol-Version": "2025-11-25",
    }
    if token is not None:
        headers["Authorization"] = "Bearer " + token
    body = {"jsonrpc": "2.0", "id": 1, "method": "tools/call",
            "params": {"name": tool, "arguments": {}}}
    return mcp.request("/mcp", json.dumps(body).encode(), headers)


def verify_tool(mcp, access, tool, expected):
    status, _, body = mcp_call(mcp, access, tool)
    require(status == 200, f"{tool} returned HTTP {status}")
    result = json_object(body)["result"]
    require(result["isError"] is False and result["content"] == [{"type": "text", "text": expected}],
            f"unexpected {tool} result from the stub")


def rejected_by_frontdoor(mcp, token):
    status, headers, _ = mcp_call(mcp, token)
    require(status == 401, f"front door returned HTTP {status} for a refused token")
    require(headers.get("WWW-Authenticate", "").endswith(', error="invalid_token"'),
            "front door omitted the invalid_token challenge")


def discovery_document(browser, issuer):
    status, headers, raw = browser.request(issuer + ".well-known/openid-configuration")
    require(status == 200 and headers.get_content_type() == "application/json",
            "could not read OpenID provider metadata")
    doc = json_object(raw)
    for field, value in {
        "issuer": issuer,
        "authorization_endpoint": browser.origin + "/application/o/authorize/",
        "token_endpoint": browser.origin + "/application/o/token/",
        "jwks_uri": issuer + "jwks/",
    }.items():
        require(doc.get(field) == value, f"provider metadata {field} did not match")
    for field, required in {
        "scopes_supported": SCOPES,
        "response_types_supported": ["code"],
        "grant_types_supported": ["authorization_code", "refresh_token"],
        "code_challenge_methods_supported": ["S256"],
        "token_endpoint_auth_methods_supported": ["client_secret_post", "client_secret_basic"],
        "id_token_signing_alg_values_supported": ["RS256"],
    }.items():
        require(set(required) <= set(doc.get(field, [])), f"provider metadata missing {field}")
    require("registration_endpoint" not in doc, "provider advertises dynamic client registration")
    return doc


def protected_metadata(mcp, issuer):
    status, headers, _ = mcp_call(mcp)
    challenge = (
        f'Bearer resource_metadata="{RESOURCE.removesuffix("/mcp")}{METADATA}", '
        f'scope="{" ".join(SCOPES)}"'
    )
    require(status == 401 and headers.get("WWW-Authenticate") == challenge,
            "anonymous call did not return Claude's resource metadata challenge")
    status, headers, raw = mcp.request(METADATA)
    require(status == 200 and headers.get_content_type() == "application/json",
            "could not read protected resource metadata")
    doc = json_object(raw)
    require(doc == {
        "resource": RESOURCE, "authorization_servers": [issuer],
        "scopes_supported": SCOPES, "bearer_methods_supported": ["header"],
    }, "protected resource metadata did not match")


def run_cases(signin, mcp, jwks, scratch, compose, door_with_different_owner):
    failures = []

    def case(label, check):
        try:
            result = check()
        except ProofFailure as error:
            print(f"FAIL {label} — {error}", flush=True)
            failures.append(label)
            return None
        except (KeyError, TypeError, ValueError, URLError) as error:
            print(f"FAIL {label} — unexpected response ({type(error).__name__})", flush=True)
            failures.append(label)
            return None
        print(f"PASS {label}", flush=True)
        return result

    def access_claims(token, audience):
        claims = signed_claims(token, jwks, scratch)
        require(claims.get("iss") == signin.issuer, "access token issuer changed")
        require(claims.get("aud") == audience, "access token audience changed")
        require(claims.get("azp") == CLIENT, "access token azp changed")
        require(claims.get("sub") == signin.subject, "access token subject changed")
        require(isinstance(claims.get("jti"), str) and claims["jti"].strip(), "access token has no jti")
        require(set(claims.get("scope", "").split()) == set(SCOPES), "access token scope changed")
        issued, expires = claims.get("iat"), claims.get("exp")
        require(type(issued) is int and type(expires) is int and 0 < expires - issued <= 300,
                "signed access token lifetime was outside 1 to 300 seconds")
        return claims

    def initial_sign_in():
        code, nonce = signin.code(expected_consents=1)
        grant = signin.exchange(code)
        return code, nonce, grant

    def id_token_denied(token, nonce):
        claims = signed_claims(token, jwks, scratch)
        require(claims.get("nonce") == nonce, "ID token nonce changed")
        require(claims.get("iss") == signin.issuer and claims.get("sub") == signin.subject,
                "ID token issuer or subject changed")
        require(claims.get("aud") == [CLIENT, RESOURCE], "ID token audience changed")
        require("azp" not in claims and "scope" not in claims, "ID token has access-token claims")
        rejected_by_frontdoor(mcp, token)

    def refreshed(token, basic=False):
        grant = signin.refresh(token, basic=basic)
        require(grant["refresh_token"] != token, "refresh token was not rotated")
        access_claims(grant["access_token"], [CLIENT, RESOURCE])
        verify_tool(mcp, grant["access_token"], "session_list", "sessions: none")
        return grant["refresh_token"]

    def disabled(grant):
        token = grant["refresh_token"]
        access = grant["access_token"]
        claims = access_claims(access, [CLIENT, RESOURCE])
        signin.owner_disabled(worker(compose, "disable"))
        try:
            signin.refresh(token, error="invalid_grant")
            require(time() < claims["exp"], "pre-disable access token already expired during the test")
            verify_tool(mcp, access, "session_list", "sessions: none")
        finally:
            require(worker(compose, "enable")["active"] is True, "fixture user was not re-enabled")
        return access, claims["exp"]

    def impersonator_denied():
        browser = Browser(signin.owner.origin, signin.owner.context)
        owner_pk = worker(compose, "impersonator")["owner"]
        browser.login("duet-proof-impersonator")
        signin.denied(browser, "S256")
        browser.impersonate(owner_pk)
        signin.denied(browser, "S256")

    def identity_changed_at_consent():
        # Authentik checks the policy when a sign-in starts, not when it ends. The owner starts
        # one, and impersonates another user at the consent prompt. The result must be useless.
        browser = Browser(signin.owner.origin, signin.owner.context)
        browser.login("duet-proof-owner")
        other = worker(compose, "owner-admin")
        try:
            response, _, _ = signin.authorization(browser)
            result = browser.follow_flow(response, before_consent=lambda: browser.impersonate(
                other["second"], "duet-proof-second", "duet-proof-owner"))
            require(result[-1] == 1, "expected one consent prompt")
            if len(result) != 3 or "code" not in result[1]:
                print("OBSERVED identity change at consent: Authentik gave no code", flush=True)
                return
            code = result[1]["code"][0]
            signin.issued[code] = "code"
            grant = signin.exchange(code)
            for _ in range(2):
                claims = signed_claims(grant["access_token"], jwks, scratch)
                require(claims.get("aud") == CLIENT, "another user's token has the resource audience")
                require(claims.get("sub") == other["second_subject"], "expected the impersonated user's token")
                rejected_by_frontdoor(mcp, grant["access_token"])
                rejected_by_frontdoor(mcp, grant["id_token"])
                grant = signin.refresh(grant["refresh_token"])
            print("OBSERVED identity change at consent: tokens of the other user, without the resource audience",
                  flush=True)
        finally:
            worker(compose, "owner-plain")

    def removed():
        left = worker(compose, "remove")["left"]
        require(not left, f"the removal left {', '.join(left)}")
        status, _, _ = signin.client.request(ISSUER_PATH + ".well-known/openid-configuration")
        require(status == 404, f"the removed app still answers with HTTP {status}")

    def code_after_disable():
        signin.owner.login("duet-proof-owner")
        code, _ = signin.code()
        signin.owner_disabled(worker(compose, "disable"))
        try:
            signin.exchange(code, error="invalid_grant")
        finally:
            require(worker(compose, "enable")["active"] is True, "fixture user was not re-enabled")
        signin.exchange(code, error="invalid_grant")

    def no_working_credential_in_logs():
        # Authentik logs a code or refresh token that it refuses. Only dead ones may appear,
        # and only after they died: one that is dead by now may have worked when it was logged.
        logs = subprocess.run([*compose, "logs", "--no-color", "--no-log-prefix", "--timestamps", "server", "worker",
                               "postgresql"], check=False, capture_output=True, text=True, timeout=45)
        require(logs.returncode == 0 and '"level"' in logs.stdout and "PostgreSQL" in logs.stdout,
                "could not read the logs")
        door = (scratch / "frontdoor.log").read_text()
        require("allowed" in door or "outcome" in door, "could not read the front door's log")
        for value, kind in signin.issued.items():
            require(value not in door, f"the front door logged a {kind}")
        dead, working = 0, {}
        for raw in logs.stdout.splitlines():
            stamp, _, line = raw.partition(" ")
            for value in [value for value in signin.issued if value in line]:
                written = datetime.fromisoformat(stamp[:26].rstrip("Z") + "+00:00").timestamp()
                if value in signin.dead and written >= signin.dead[value]:
                    dead += 1
                    continue
                # Name the message and field, never a value.
                fields, event = [], "a line that is not JSON"
                try:
                    entry = json.loads(line)
                    fields = [key for key, field in entry.items() if value in json.dumps(field)]
                    event = "the event text" if "event" in fields else str(entry.get("event"))[:60]
                    event += f" of {str(entry.get('logger'))[:60]}"
                except (ValueError, AttributeError):
                    pass
                item = f"{signin.issued[value]} in {fields} of {event}"
                working[item] = working.get(item, 0) + 1
        for item, count in sorted(working.items()):
            print(f"LEAK {count} x {item}", flush=True)
        require(dead > 0, "the check found no refused credential, so it proves nothing")
        require(not working, "a credential was in a log while it still worked")
        print(f"OBSERVED Authentik and PostgreSQL logs: {dead} line(s) with a dead credential, none with one that worked", flush=True)

    def fresh_grant():
        signin.owner.login("duet-proof-owner")
        return signin.exchange(signin.code()[0])

    def observe_session_refresh(token, action):
        grant = signin.refresh(token, observe_invalid_grant=True)
        if grant is None:
            print(f"OBSERVED {action}: refresh returned HTTP 400 invalid_grant with no token", flush=True)
            return
        require(grant["refresh_token"] != token, "refresh token was not rotated")
        access = grant["access_token"]
        access_claims(access, [CLIENT, RESOURCE])
        verify_tool(mcp, access, "session_list", "sessions: none")
        print(f"OBSERVED {action}: refresh rotated the token and the front door accepted the new access token",
              flush=True)

    def after_logout():
        grant = fresh_grant()
        require(worker(compose, "owner-sessions")["count"] == 1, "expected one signed-in owner session")
        signin.owner.logout()
        require(worker(compose, "owner-sessions")["count"] == 0, "logout did not delete the owner session")
        observe_session_refresh(grant["refresh_token"], "owner logout")

    def after_admin_delete():
        grant = fresh_grant()
        admin = worker(compose, "admin-session")
        signin.issued[admin["token"]] = "administrator token"
        path = f"/api/v3/core/authenticated_sessions/{admin['session']}/"
        status, _, _ = signin.client.request(path, headers={"Authorization": "Bearer " + admin["token"]},
                                             method="DELETE")
        require(status == 204, f"administrator session deletion returned HTTP {status}")
        signin.owner.check_logged_out()
        require(worker(compose, "owner-sessions")["count"] == 0, "admin did not delete the owner session")
        observe_session_refresh(grant["refresh_token"], "administrator session deletion")

    def different_owner(grant):
        with door_with_different_owner() as different_door:
            refreshed_grant = signin.refresh(grant["refresh_token"])
            access = refreshed_grant["access_token"]
            access_claims(access, [CLIENT, RESOURCE])
            verify_tool(mcp, access, "session_list", "sessions: none")
            rejected_by_frontdoor(different_door, access)
        return refreshed_grant["refresh_token"]

    def expired(access, expires):
        # The front door deliberately allows 30 seconds of clock skew for exp.
        sleep(max(0, expires + 31 - time()))
        rejected_by_frontdoor(mcp, access)

    def raised(token):
        errors_before = worker(compose, "raise")["errors"]
        grant = signin.refresh(token)
        access_claims(grant["access_token"], CLIENT)
        rejected_by_frontdoor(mcp, grant["access_token"])
        require(worker(compose, "mapping-errors")["errors"] > errors_before,
                "Authentik logged no mapping evaluation error")

    case("Claude protected resource metadata", lambda: protected_metadata(mcp, signin.issuer))
    case("missing PKCE refused", lambda: signin.denied(signin.owner, None))
    case("plain PKCE refused", lambda: signin.denied(signin.owner, "plain"))
    case("second signed-in user refused", lambda: signin.denied(signin.second, "S256"))
    case("administrator refused as itself and while impersonating the owner", impersonator_denied)
    case("different redirect refused at authorize",
         lambda: signin.denied(signin.owner, "S256", OTHER_CALLBACK))
    first = case("S256 sign-in, explicit consent and unchanged state", initial_sign_in)
    if first:
        code, nonce, grant = first
        access = grant["access_token"]
        original_refresh = grant["refresh_token"]
        case("exact signed access token claims", lambda: access_claims(access, [CLIENT, RESOURCE]))
        case("second sign-in uses the saved consent", lambda: signin.code(expected_consents=0))
        case("signed ID token has nonce and is refused as a bearer",
             lambda: id_token_denied(grant["id_token"], nonce))
        case("real front door calls stub opwork",
             lambda: verify_tool(mcp, access, "backlog_find", "search result-marker"))
        case("redeemed code refused", lambda: signin.exchange(code, error="invalid_grant"))
        case("wrong verifier refused",
             lambda: signin.exchange(signin.code()[0], verifier=token_urlsafe(48), error="invalid_grant"))
        case("different redirect refused at the token endpoint",
             lambda: signin.exchange(signin.code()[0], redirect=OTHER_CALLBACK, error="invalid_client"))
        case("wrong client secret refused for code",
             lambda: signin.exchange(signin.code()[0], secret="wrong-fixture-secret", error="invalid_client"))
        case("wrong client secret refused for refresh",
             lambda: signin.refresh(original_refresh, secret="wrong-fixture-secret", error="invalid_client"))
        case("wrong client secret refused with Basic authentication",
             lambda: signin.token({"grant_type": "refresh_token", "refresh_token": original_refresh},
                                  "wrong-fixture-secret", "invalid_client", basic=True))
        current = case("refresh rotates and the new access token calls the stub operator",
                       lambda: refreshed(original_refresh))
        if current:
            case("replayed refresh returns invalid_grant",
                 lambda: signin.refresh(original_refresh, error="invalid_grant"))
            current = case("newest refresh remains usable after replay, with Basic authentication",
                           lambda: refreshed(current, basic=True))
        case("identity changed at the consent prompt gives nothing the front door accepts",
             identity_changed_at_consent)
        before_disable = case("fresh owner grant before disable", fresh_grant)
        expiry_check = None
        if before_disable:
            expiry_check = case("disabled owner refresh returns HTTP 400 invalid_grant with no token and old access still works",
                                lambda: disabled(before_disable))
            case("re-enabled owner still gets HTTP 400 invalid_grant for the deleted refresh token",
                 lambda: signin.refresh(before_disable["refresh_token"], error="invalid_grant"))
        case("code redeemed after the owner is disabled returns HTTP 400 invalid_grant with no token", code_after_disable)
        case("observe refresh after owner logs out of Authentik", after_logout)
        case("observe refresh after administrator deletes the login session", after_admin_delete)
        control = case("fresh enabled owner grant for the front-door pin and mapping tests", fresh_grant)
        if control:
            current = case("front door with a changed owner pin refuses a valid refreshed token",
                           lambda: different_owner(control))
            if current:
                case("mapping error yields no resource audience and front door refuses it", lambda: raised(current))
        case("the captured logs hold no known credential while it works", no_working_credential_in_logs)
        if expiry_check and not failures:
            case("pre-disable access token gets 401 after expiry and clock leeway", lambda: expired(*expiry_check))
        case("the removal blueprint removes the app, its policy, scope and grants", removed)
    require(not failures, f"{len(failures)} Authentik proof case(s) failed")


def main():
    binary, scratch_path, upstream, *compose = sys.argv[1:]
    scratch = Path(scratch_path)
    require(IPv4Address(upstream).is_private, "expected an internal Authentik bridge address")
    context = ssl.create_default_context(cafile=scratch / "tls.crt")
    with ExitStack() as stack:
        origin = stack.enter_context(tls_server(proxy_handler(upstream), scratch))
        browser = Browser(origin, context)
        wait_for(lambda: browser.request("/-/health/ready/")[0] == 200, "Authentik HTTP readiness")

        def seed_when_ready():
            setup = worker(compose, "seed")
            return None if setup.get("waiting") else setup

        setup = wait_for(seed_when_ready, "Authentik default flows and scopes")
        print("PASS Authentik imported the mounted signing key, and the blueprint needs it", flush=True)
        print("PASS applied pinned blueprint with synthetic owner hash", flush=True)
        issuer = origin + ISSUER_PATH
        discovery = discovery_document(browser, issuer)
        status, _, raw = browser.request(discovery["jwks_uri"])
        require(status == 200, f"JWKS endpoint returned HTTP {status}")
        jwks = json_object(raw)
        require(len(jwks.get("keys", [])) == 1, "expected one Authentik signing key")
        (scratch / "jwks.json").write_bytes(raw)
        print("PASS Authentik OpenID provider metadata and public JWKS", flush=True)
        browser.login("duet-proof-owner")
        other = Browser(origin, context)
        other.login("duet-proof-second")
        print("PASS both synthetic users authenticated to Authentik", flush=True)
        operator = stack.enter_context(tls_server(StubOperator, scratch))
        mcp = stack.enter_context(frontdoor(binary, scratch, operator, issuer, setup["subject"]))
        run_cases(SignIn(issuer, browser, other, setup, discovery), mcp, jwks, scratch, compose,
                  lambda: frontdoor(binary, scratch, operator, issuer, "different-synthetic-owner"))


if __name__ == "__main__":
    try:
        main()
    except ProofFailure as error:
        sys.exit(f"Authentik proof failed — {error}")
    except Exception as error:
        # OAuth responses, subprocess output and URLs may hold disposable credentials.
        sys.exit(f"Authentik proof stopped on an unexpected {type(error).__name__}")
