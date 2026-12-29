"""Exercise the real Authentik flows and JWTs against the built front door."""

from base64 import b64decode, urlsafe_b64decode, urlsafe_b64encode
from contextlib import contextmanager, ExitStack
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
from time import monotonic, sleep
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
        self.cookies = CookieJar()
        self.opener = build_opener(
            ProxyHandler({}), NoRedirect(), HTTPCookieProcessor(self.cookies),
            HTTPSHandler(context=context),
        )

    def request(self, target, data=None, headers=None):
        url = urljoin(self.origin, target)
        parsed = urlsplit(url)
        require(f"{parsed.scheme}://{parsed.netloc}" == self.origin,
                "refused to contact an address outside the fixture")
        req = Request(url, data=data, headers=headers or {})
        try:
            response = self.opener.open(req, timeout=10)
        except HTTPError as error:
            response = error
        with response:
            return response.status, response.headers, response.read()

    def follow_flow(self, response, username=None):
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
                    consents += component == "ak-stage-consent"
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
    with subprocess.Popen(
        args, env={"PATH": os.defpath, "XDG_RUNTIME_DIR": str(scratch)},
        stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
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
        self.client_secret = setup["client_secret"]
        self.subject = setup["subject"]
        self.authorize_url = discovery["authorization_endpoint"]
        self.token_url = discovery["token_endpoint"]
        self.verifier = token_urlsafe(48)
        self.challenge = b64url(sha256(self.verifier.encode()).digest())

    def authorization(self, browser, method="S256", redirect=CALLBACK):
        state = "state +%/" + token_urlsafe(16)
        nonce = token_urlsafe(24)
        params = {
            "client_id": CLIENT, "response_type": "code", "scope": " ".join(SCOPES),
            "redirect_uri": redirect, "resource": RESOURCE, "state": state, "nonce": nonce,
        }
        if method is not None:
            params["code_challenge_method"] = method
            params["code_challenge"] = self.challenge if method == "S256" else self.verifier
        response = browser.request(self.authorize_url + "?" + urlencode(params))
        return response, state, nonce

    def code(self, consent_required=False):
        response, state, nonce = self.authorization(self.owner)
        result = self.owner.follow_flow(response)
        require(len(result) == 3 and result[0] == CALLBACK, "expected an authorization code callback")
        _, params, consents = result
        require("error" not in params and len(params.get("code", [])) == 1, "no authorization code")
        require(params.get("state") == [state], "state changed at the callback")
        if consent_required:
            require(consents == 1, "first sign-in did not require explicit consent")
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

    def token(self, params, secret=None, error=None):
        form = {
            "client_id": CLIENT,
            "client_secret": self.client_secret if secret is None else secret,
            **params,
        }
        status, _, raw = self.owner.request(self.token_url, urlencode(form).encode(), {
            "Content-Type": "application/x-www-form-urlencoded",
        })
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
        else:
            require(result.get("token_type") == "Bearer", "expected a Bearer token response")
            require(set(result.get("scope", "").split()) == set(SCOPES), "token response scope changed")
            require(result.get("expires_in") == 300, "expected the configured five-minute access token")
            require(all(isinstance(result.get(key), str) and result[key]
                        for key in ("access_token", "refresh_token", "id_token")),
                    "token response is missing an access, refresh, or ID token")
        return result

    def exchange(self, code, *, verifier=None, redirect=CALLBACK, secret=None, error=None):
        return self.token({
            "grant_type": "authorization_code", "code": code, "redirect_uri": redirect,
            "code_verifier": self.verifier if verifier is None else verifier,
        }, secret, error)

    def refresh(self, token, *, secret=None, error=None):
        return self.token({"grant_type": "refresh_token", "refresh_token": token}, secret, error)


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


def run_cases(signin, mcp, jwks, scratch, compose):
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
        require(set(claims.get("scope", "").split()) == set(SCOPES), "access token scope changed")
        return claims

    def initial_sign_in():
        code, nonce = signin.code(consent_required=True)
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

    def refreshed(token):
        grant = signin.refresh(token)
        require(grant["refresh_token"] != token, "refresh token was not rotated")
        access_claims(grant["access_token"], [CLIENT, RESOURCE])
        verify_tool(mcp, grant["access_token"], "session_list", "sessions: none")
        return grant["refresh_token"]

    def disabled(token):
        require(worker(compose, "disable")["active"] is False, "fixture user is still active")
        try:
            grant = signin.refresh(token)
            access_claims(grant["access_token"], CLIENT)
            rejected_by_frontdoor(mcp, grant["access_token"])
            return grant["refresh_token"]
        finally:
            require(worker(compose, "enable")["active"] is True, "fixture user was not re-enabled")

    def raised(token):
        errors_before = worker(compose, "raise")["errors"]
        grant = signin.refresh(token)
        access_claims(grant["access_token"], CLIENT)
        rejected_by_frontdoor(mcp, grant["access_token"])
        require(worker(compose, "mapping-errors")["errors"] > errors_before,
                "Authentik logged no mapping evaluation error")

    def mapping_control():
        # Authentik clears the browser session on deactivation. Establish an
        # active sign-in before testing the independent mapping failure.
        signin.owner.login("duet-proof-owner")
        return refreshed(signin.exchange(signin.code()[0])["refresh_token"])

    case("Claude protected resource metadata", lambda: protected_metadata(mcp, signin.issuer))
    case("missing PKCE refused", lambda: signin.denied(signin.owner, None))
    case("plain PKCE refused", lambda: signin.denied(signin.owner, "plain"))
    case("second signed-in user refused", lambda: signin.denied(signin.second, "S256"))
    case("different redirect refused at authorize",
         lambda: signin.denied(signin.owner, "S256", OTHER_CALLBACK))
    first = case("S256 sign-in, explicit consent and unchanged state", initial_sign_in)
    if first:
        code, nonce, grant = first
        access = grant["access_token"]
        original_refresh = grant["refresh_token"]
        case("exact signed access token claims", lambda: access_claims(access, [CLIENT, RESOURCE]))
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
        current = case("refresh rotates and the new access token calls the stub operator",
                       lambda: refreshed(original_refresh))
        if current:
            case("replayed refresh returns invalid_grant",
                 lambda: signin.refresh(original_refresh, error="invalid_grant"))
            current = case("newest refresh remains usable after replay", lambda: refreshed(current))
            if current:
                case("disabled user refresh yields no resource audience and front door refuses it",
                     lambda: disabled(current))
                # Use a fresh authenticated grant so a failure in the disabled case
                # cannot masquerade as the mapping-error refusal.
                control = case("active user works before injecting a mapping error", mapping_control)
                if control:
                    case("mapping error yields no resource audience and front door refuses it",
                         lambda: raised(control))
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
        run_cases(SignIn(issuer, browser, other, setup, discovery), mcp, jwks, scratch, compose)


if __name__ == "__main__":
    try:
        main()
    except ProofFailure as error:
        sys.exit(f"Authentik proof failed — {error}")
    except Exception as error:
        # OAuth responses, subprocess output and URLs may hold disposable credentials.
        sys.exit(f"Authentik proof stopped on an unexpected {type(error).__name__}")
