"""Run by the Authentik worker's Django shell against its disposable database."""

from hashlib import sha256
import json
import os
from pathlib import Path

from authentik.blueprints.v1.importer import Importer
from authentik.core.models import Application, AuthenticatedSession, Group, Token, TokenIntents, User
from authentik.crypto.models import CertificateKeyPair
from authentik.events.models import Event, EventAction
from authentik.flows.models import Flow
from authentik.policies.expression.models import ExpressionPolicy
from authentik.policies.models import PolicyBinding
from authentik.providers.oauth2.models import (
    AccessToken, AuthorizationCode, OAuth2Provider, RefreshToken, ScopeMapping,
)
from authentik.stages.consent.models import UserConsent
from authentik.tenants.models import Tenant


SIGNING_KEY = "dev-env-duet-signing-1"


def emit(**data):
    print("DUET_PROOF " + json.dumps(data), flush=True)


def seed():
    flows = (
        "default-authentication-flow",
        "default-invalidation-flow",
        "default-provider-authorization-explicit-consent",
        "default-provider-invalidation-flow",
    )
    if not all(Flow.objects.filter(slug=slug).exists() for slug in flows):
        return {"waiting": True}
    if not ScopeMapping.objects.filter(scope_name="offline_access").exists():
        return {"waiting": True}
    # Authentik itself imports the mounted key pair, as it does in the cluster.
    if not CertificateKeyPair.objects.exclude(key_data="").filter(name=SIGNING_KEY).exists():
        return {"waiting": True}

    for username in ("duet-proof-owner", "duet-proof-second"):
        user = User(username=username, name=username, is_active=True)
        user.set_password("synthetic-browser-password")
        user.save()

    subject = str(User.objects.get(username="duet-proof-owner").uuid)
    source = Path("/proof/100-dev-env-duet-oidc.yaml").read_text()
    placeholder = 'OWNER_SHA256 = "' + "0" * 64 + '"'
    if source.count(placeholder) != 2:
        return {"failure": "expected two owner hash placeholders"}
    owner_hash = sha256(subject.encode()).hexdigest()
    source = source.replace(placeholder, f'OWNER_SHA256 = "{owner_hash}"')
    # A key of the same name that Authentik did not import is not Duet's key.
    imported = CertificateKeyPair.objects.get(name=SIGNING_KEY)
    managed, imported.managed = imported.managed, None
    imported.save()
    missing = Importer.from_string(source)
    if missing.validate()[0] or missing.apply() or OAuth2Provider.objects.filter(client_id="dev-env-duet").exists():
        return {"failure": "the blueprint was accepted without its imported signing key"}
    imported.managed = managed
    imported.save()
    # A provider from a backup, with an older generation's name, is not adopted either.
    flow = Flow.objects.get(slug="default-provider-authorization-explicit-consent")
    restored = OAuth2Provider.objects.create(
        name="dev-env-duet-0", client_id="dev-env-duet", authorization_flow=flow, invalidation_flow=flow,
    )
    adopting = Importer.from_string(source)
    if (adopting.validate()[0] or adopting.apply() or OAuth2Provider.objects.filter(name="dev-env-duet-1").exists()
            or Application.objects.filter(slug="dev-env-duet").exists()):
        return {"failure": "the blueprint was accepted beside a restored provider"}
    restored.delete()
    importer = Importer.from_string(source)
    valid, logs = importer.validate()
    if not valid:
        # Report only fixed event names. Attributes can contain provider data.
        return {"failure": "blueprint validation failed", "events": [log.event for log in logs]}
    if not importer.apply():
        return {"failure": "blueprint application failed"}
    provider = OAuth2Provider.objects.get(client_id="dev-env-duet")
    if provider.signing_key is None or provider.signing_key.name != SIGNING_KEY:
        return {"failure": "the app does not sign with its own key"}
    return {"subject": subject, "client_secret": provider.client_secret}


def run():
    mode = os.environ["PROOF_MODE"]
    tenants = Tenant.objects.filter(ready=True)
    if mode == "seed" and not tenants.exists():
        return {"waiting": True}
    with tenants.get():
        if mode == "seed":
            return seed()
        if mode in ("disable", "enable"):
            owner = User.objects.get(username="duet-proof-owner")
            owner.is_active = mode == "enable"
            owner.save(update_fields=["is_active"])
            owner.refresh_from_db()
            grants = sum(model.objects.including_expired().filter(user=owner).count()
                         for model in (AuthorizationCode, RefreshToken))
            return {"active": owner.is_active, "grants": grants}
        if mode == "impersonator":
            user = User(username="duet-proof-impersonator", name="Proof impersonator", is_active=True)
            user.set_password("synthetic-browser-password")
            user.save()
            user.groups.add(Group.objects.create(name="duet-proof-impersonators", is_superuser=True))
            return {"owner": User.objects.get(username="duet-proof-owner").pk}
        if mode in ("owner-admin", "owner-plain"):
            # The real owner is an Authentik administrator. Saved consent would skip the prompt.
            owner = User.objects.get(username="duet-proof-owner")
            admins = Group.objects.get(name="duet-proof-impersonators")
            if mode == "owner-admin":
                owner.groups.add(admins)
                UserConsent.objects.filter(user=owner).delete()
            else:
                owner.groups.remove(admins)
            second = User.objects.get(username="duet-proof-second")
            return {"second": second.pk, "second_subject": str(second.uuid)}
        if mode == "remove":
            provider = OAuth2Provider.objects.get(client_id="dev-env-duet").pk
            source = Path("/proof/100-dev-env-duet-oidc-remove.yaml").read_text()
            # Twice: Authentik applies a listed blueprint again and again.
            for _ in range(2):
                importer = Importer.from_string(source)
                if not importer.validate()[0] or not importer.apply():
                    return {"failure": "the removal blueprint failed"}
            left = {
                "application": Application.objects.filter(slug="dev-env-duet"),
                "provider": OAuth2Provider.objects.filter(pk=provider),
                "scope": ScopeMapping.objects.filter(name="dev-env-duet"),
                "policy": ExpressionPolicy.objects.filter(name="dev-env-duet-owner-and-s256"),
                "binding": PolicyBinding.objects.filter(policy__name="dev-env-duet-owner-and-s256"),
                "consent": UserConsent.objects.including_expired().filter(application__slug="dev-env-duet"),
                "codes": AuthorizationCode.objects.including_expired().filter(provider_id=provider),
                "access tokens": AccessToken.objects.including_expired().filter(provider_id=provider),
                "refresh tokens": RefreshToken.objects.including_expired().filter(provider_id=provider),
            }
            return {"left": sorted(name for name, rows in left.items() if rows.exists())}
        if mode in ("owner-sessions", "admin-session"):
            sessions = AuthenticatedSession.objects.filter(user__username="duet-proof-owner")
            if mode == "owner-sessions":
                return {"count": sessions.count()}
            admin = User.objects.create(username="duet-proof-admin", name="Proof administrator")
            admin.groups.add(Group.objects.create(name="duet-proof-admins", is_superuser=True))
            token = Token.objects.create(identifier="duet-proof-admin", intent=TokenIntents.INTENT_API, user=admin)
            return {"session": str(sessions.get().uuid), "token": token.key}
        if mode == "raise":
            # After the unmodified mapping has run, inject a fault in this throwaway
            # database so the refresh exercises Authentik's mapping error path.
            mapping = ScopeMapping.objects.get(name="dev-env-duet")
            mapping.expression = 'raise RuntimeError("duet-proof mapping fault")'
            mapping.save(update_fields=["expression"])
        if mode in ("raise", "mapping-errors"):
            errors = Event.objects.filter(
                action=EventAction.CONFIGURATION_ERROR,
                context__message="Failed to evaluate property-mapping: 'dev-env-duet'",
            ).count()
            return {"errors": errors}
        return {"failure": "unknown fixture operation"}


try:
    emit(**run())
except Exception as error:
    emit(failure=type(error).__name__)
