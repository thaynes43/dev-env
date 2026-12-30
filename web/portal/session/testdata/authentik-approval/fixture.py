"""Manage synthetic records through the worker's Django shell."""

import json
import os
from secrets import token_urlsafe

from django.db import transaction

from authentik.core.models import Application, AuthenticatedSession, Group, Token, TokenIntents, User
from authentik.crypto.models import CertificateKeyPair
from authentik.flows.models import Flow, FlowStageBinding
from authentik.policies.expression.models import ExpressionPolicy
from authentik.policies.models import PolicyBinding
from authentik.providers.oauth2.models import OAuth2Provider, RefreshToken, ScopeMapping
from authentik.stages.authenticator_validate.models import AuthenticatorValidateStage
from authentik.stages.authenticator_webauthn.models import AuthenticatorWebAuthnStage, WebAuthnDevice
from authentik.stages.user_login.models import UserLoginStage
from authentik.tenants.models import Tenant

USERS = ("close", "logout", "delete", "separation", "lifetime", "expiry", "boundary",
         "rotate", "group", "revoke", "disable", "binding", "passkey")
ALLOWED_GROUP = "approval-operators"
DEFAULT_AUTHENTICATION = "default-authentication-flow"
AUTHORIZATION = "default-provider-authorization-explicit-consent"
INVALIDATION = "default-provider-invalidation-flow"


def setup(origin, app_origin=None, approval_slug="approval"):
    flows = {flow.slug: flow for flow in Flow.objects.filter(
        slug__in=(DEFAULT_AUTHENTICATION, AUTHORIZATION, INVALIDATION, "default-invalidation-flow")
    )}
    scopes = {mapping.scope_name: mapping for mapping in ScopeMapping.objects.filter(
        managed__in=[f"goauthentik.io/providers/oauth2/scope-{scope}"
                     for scope in ("openid", "profile", "offline_access")]
    )}
    login_stage = UserLoginStage.objects.filter(name="default-authentication-login").first()
    if len(flows) != 4 or len(scopes) != 3 or login_stage is None:
        return {"waiting": True}
    if login_stage.session_duration != "seconds=0" or login_stage.remember_me_offset != "seconds=0":
        raise ValueError("Expected the default browser-session duration")

    signing_key = None
    if app_origin:
        signing_key = CertificateKeyPair.objects.filter(name="authentik Self-signed Certificate").first()
        if signing_key is None:
            return {"waiting": True}

    password = token_urlsafe(30)
    labels = ("walk",) if app_origin else USERS
    with transaction.atomic():
        operators = Group.objects.create(name=ALLOWED_GROUP)
        unrelated = Group.objects.create(name="unrelated-group")
        for label in labels:
            user = User.objects.create_user(username=f"proof-{label}", password=password)
            user.groups.add(operators, unrelated)

        admin_password = token_urlsafe(30)
        admin = User.objects.create_user(username="proof-admin", password=admin_password)
        admin.groups.add(Group.objects.create(name="proof-admins", is_superuser=True))
        admin_token = Token.objects.create(
            identifier="proof-admin", user=admin, intent=TokenIntents.INTENT_API,
            key=token_urlsafe(48),
        )

        # Profile does not expose unrelated groups, and UserInfo reads fresh membership.
        portal_claims = ', "portal_is_active": current.is_active, "portal_is_admin": bool(groups)' if app_origin else ""
        profile = ScopeMapping.objects.create(
            name="Approval fixture profile", scope_name="profile", description="Approval profile",
            expression=f"""from authentik.core.models import User
current = User.objects.get(pk=user.pk)
groups = list(current.groups.filter(name={ALLOWED_GROUP!r}).values_list("name", flat=True))
return {{"preferred_username": current.username, "groups": groups{portal_claims}}}
""",
        )
        pkce = ExpressionPolicy.objects.create(
            name="Fixture requires S256",
            expression="""return bool(request.context.get("oauth_code_challenge")) and (
    request.context.get("oauth_code_challenge_method") == "S256"
)
""",
        )

        clients = {}
        for slug in ("approval", "other"):
            provider = OAuth2Provider(
                name="Approvals" if app_origin and slug == "approval" else slug, client_id=slug, client_type="confidential",
                authentication_flow=flows[DEFAULT_AUTHENTICATION],
                authorization_flow=flows[AUTHORIZATION],
                invalidation_flow=flows[INVALIDATION],
                grant_types=["authorization_code", "refresh_token"],
                sub_mode="user_uuid", issuer_mode="per_provider",
                access_token_validity="minutes=5", refresh_token_validity="days=30",
                refresh_token_threshold="seconds=1",
                signing_key=signing_key if slug == "approval" else None,
            )
            provider._redirect_uris = [{
                "matching_mode": "strict",
                "url": f"{app_origin}/auth/callback" if app_origin and slug == "approval"
                       else f"{origin}/proof/callback/{slug}",
                "redirect_uri_type": "authorization",
            }]
            provider.save()
            app = Application.objects.create(
                name="Approvals" if app_origin and slug == "approval" else slug,
                slug=approval_slug if slug == "approval" else slug, provider=provider, policy_engine_mode="all",
            )
            PolicyBinding.objects.create(target=app, policy=pkce, order=0, failure_result=False)
            if slug == "approval":
                provider.property_mappings.set([scopes["openid"], profile, scopes["offline_access"]])
                PolicyBinding.objects.create(target=app, group=operators, order=1, failure_result=False)
            else:
                provider.property_mappings.set([scopes["openid"], scopes["profile"]])
            clients[slug] = provider.client_secret
    result = {"password": password, "admin": admin_token.key, "clients": clients}
    if app_origin:
        result.update({"subject": str(user.uuid), "admin_password": admin_password})
    return result


def apply(op, args):
    tenants = Tenant.objects.filter(ready=True)
    if op == "setup" and not tenants.exists():
        return {"waiting": True}
    with tenants.get():
        if op == "setup":
            return setup(args["origin"], args.get("app_origin"), args.get("approval_slug", "approval"))
        provider = OAuth2Provider.objects.get(client_id="approval")
        if op == "passkey-enrollment":
            flow = Flow.objects.create(
                slug="approval-fixture-enroll", name="Enroll fixture passkey",
                title="Enroll fixture passkey", designation="stage_configuration",
                authentication="require_authenticated",
            )
            stage = AuthenticatorWebAuthnStage.objects.create(
                name="approval-fixture-enroll", authenticator_attachment="platform",
                user_verification="required", resident_key_requirement="required",
                configure_flow=flow,
            )
            FlowStageBinding.objects.create(target=flow, stage=stage, order=0)
            return {}
        if op == "passkey-approval":
            with transaction.atomic():
                flow = Flow.objects.create(
                    slug="approval-fixture-passkey", name="Approval passkey",
                    title="Approval passkey", designation="authentication",
                )
                validator = AuthenticatorValidateStage.objects.create(
                    name="approval-fixture-passkey", device_classes=["webauthn"],
                    not_configured_action="deny", webauthn_user_verification="required",
                )
                login = UserLoginStage.objects.create(
                    name="approval-fixture-login", session_duration="seconds=0",
                )
                FlowStageBinding.objects.create(target=flow, stage=validator, order=0)
                FlowStageBinding.objects.create(target=flow, stage=login, order=1)
                provider.authentication_flow = flow
                provider.save(update_fields=["authentication_flow"])
            return {}
        if op == "default-flow":
            other_flow = OAuth2Provider.objects.get(client_id="other").authentication_flow
            default = Flow.objects.get(slug=DEFAULT_AUTHENTICATION)
            return {
                "other": other_flow.slug,
                "approval": provider.authentication_flow.slug,
                "stages": list(FlowStageBinding.objects.filter(target=default)
                               .order_by("order").values_list("order", "stage__name")),
                "session": UserLoginStage.objects.get(name="default-authentication-login").session_duration,
            }
        if op == "lifetime":
            provider.refresh_token_validity = args["validity"]
            provider.refresh_token_threshold = args["threshold"]
            provider.save(update_fields=["refresh_token_validity", "refresh_token_threshold"])
            return {}
        user = User.objects.get(username=f"proof-{args['user']}")
        if op == "passkey-device":
            return {"devices": WebAuthnDevice.objects.filter(user=user, rp_id="localhost").count()}
        if op == "sessions":
            return {"sessions": list(AuthenticatedSession.objects.filter(user=user)
                                     .order_by("uuid").values_list("uuid", "session__expires"))}
        if op == "expiry":
            rows = RefreshToken.objects.including_expired().filter(user=user, provider=provider, revoked=False)
            return {"expiries": [t.timestamp() * 1000 for t in rows.order_by("expires")
                                 .values_list("expires", flat=True)]}
        if op == "grants":
            rows = RefreshToken.objects.filter(user=user, provider=provider, revoked=False).order_by("expires")
            return {"grants": list(rows.values_list("token", flat=True))}
        if op == "add-group":
            user.groups.add(Group.objects.get(name=ALLOWED_GROUP))
            return {"added": True}
        if op == "remove-group":
            user.groups.remove(Group.objects.get(name=ALLOWED_GROUP))
            return {"removed": not user.groups.filter(name=ALLOWED_GROUP).exists()}
        if op == "set-active":
            user.is_active = args["active"]
            user.save(update_fields=["is_active"])
            user.refresh_from_db()
            return {"active": user.is_active}
        raise ValueError("Unknown fixture operation")


try:
    request = json.loads(os.environ["APPROVAL_FIXTURE_REQUEST"])
    result = apply(request["op"], request["args"])
except Exception as exc:
    # Never emit exception text or tracebacks. Django errors can include record data.
    result = {"failure": type(exc).__name__}
print("APPROVAL_FIXTURE " + json.dumps(result, default=str), flush=True)
