/*
Copyright 2024 The Crossplane Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package client

import (
	"context"
	"strings"

	xpcontroller "github.com/crossplane/crossplane-runtime/v2/pkg/controller"
	"github.com/crossplane/crossplane-runtime/v2/pkg/event"
	"github.com/crossplane/crossplane-runtime/v2/pkg/reconciler/managed"
	"github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	xpv1 "github.com/crossplane/crossplane/apis/v2/core/v2"
	"github.com/pkg/errors"
	"github.com/rossigee/provider-keycloak/internal/features"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openidclientv1beta1 "github.com/rossigee/provider-keycloak/apis/openidclient/v1beta1"
	"github.com/rossigee/provider-keycloak/apis/v1beta1"
	"github.com/rossigee/provider-keycloak/internal/clients"
	"github.com/rossigee/provider-keycloak/internal/tracing"
)

const (
	errNotClient         = "managed resource is not a Client"
	errGetProviderConfig = "cannot get ProviderConfig"
	errClientNotFound    = "Keycloak client not found"
	errCreateClient      = "cannot create Keycloak client"
	errUpdateClient      = "cannot update Keycloak client"
	errDeleteClient      = "cannot delete Keycloak client"
	errGetClient         = "cannot get Keycloak client"
	errProviderNotReady  = "provider is not ready"
)

const controllerName = "clients.openidclient.keycloak.m.crossplane.io"

// Setup creates and adds a new Controller.
func Setup(mgr ctrl.Manager, o xpcontroller.Options) error {
	opts := []managed.ReconcilerOption{
		managed.WithExternalConnector(&connector{kube: mgr.GetClient()}),
		managed.WithLogger(o.Logger.WithValues("controller", "Client")),
		managed.WithRecorder(event.NewAPIRecorder(mgr.GetEventRecorder(controllerName))),
	}
	if o.Features.Enabled(features.EnableAlphaManagementPolicies) {
		opts = append(opts, managed.WithManagementPolicies())
	}

	r := managed.NewReconciler(mgr,
		resource.ManagedKind(openidclientv1beta1.SchemeGroupVersion.WithKind("Client")),
		opts...)

	return ctrl.NewControllerManagedBy(mgr).
		Named(controllerName).
		WithOptions(o.ForControllerRuntime()).
		WithEventFilter(resource.DesiredStateChanged()).
		For(&openidclientv1beta1.Client{}).
		Complete(r)
}

type connector struct {
	kube client.Client
}

type external struct {
	kube   client.Client
	client clients.Client
}

func (c *connector) Connect(ctx context.Context, mg resource.Managed) (managed.ExternalClient, error) {
	cr, ok := mg.(*openidclientv1beta1.Client)
	if !ok {
		return nil, errors.New(errNotClient)
	}
	pcRef := cr.Spec.ProviderConfigReference
	if pcRef == nil {
		return nil, errors.New(errGetProviderConfig + ": providerConfigRef is required")
	}
	pc := &v1beta1.ProviderConfig{}
	if err := c.kube.Get(ctx, client.ObjectKey{Name: pcRef.Name}, pc); err != nil {
		return nil, errors.Wrap(err, errGetProviderConfig)
	}
	// The other 22 connectors all gate here, and errProviderNotReady was
	// already declared for it but never reached. Without the check a Client
	// reconciles against a ProviderConfig that has not been applied yet: the
	// token fetch fails inside the connector, which retries under backoff with
	// an auth error rather than reporting that the ProviderConfig is not ready.
	if pc.Status.GetCondition(xpv1.TypeReady).Status != "True" {
		return nil, errors.New(errProviderNotReady)
	}
	shared := clients.GetConnector(c.kube)
	kc, err := shared.Connect(ctx, pcRef.Name)
	if err != nil {
		return nil, errors.Wrap(err, "cannot connect to Keycloak")
	}
	return &external{kube: c.kube, client: kc}, nil
}

func (e *external) Observe(ctx context.Context, mg resource.Managed) (managed.ExternalObservation, error) {
	_, span := tracing.StartSpan(ctx, "client.observe",
		tracing.SpanAttrs("Client", mg.GetName(), "observe")...)
	defer span.End()

	cr, ok := mg.(*openidclientv1beta1.Client)
	if !ok {
		return managed.ExternalObservation{}, errors.New(errNotClient)
	}

	realmId := ""
	if cr.Spec.ForProvider.RealmId != nil {
		realmId = *cr.Spec.ForProvider.RealmId
	}
	if realmId == "" {
		return managed.ExternalObservation{}, errors.New("realmId is required")
	}

	kcClient, err := e.client.GetClient(ctx, realmId, cr.Spec.ForProvider.ClientId)
	if err != nil {
		return managed.ExternalObservation{}, errors.Wrap(err, errGetClient)
	}

	if kcClient == nil {
		return managed.ExternalObservation{ResourceExists: false}, nil
	}

	cr.Status.SetConditions(xpv1.Available().WithMessage("Keycloak client is available"))

	upToDate := clientUpToDate(&cr.Spec.ForProvider, kcClient)

	// clientUpToDate only compares flags/URLs - it has no way to see the
	// live secret (Keycloak's representation never includes it). When
	// WriteToSecretRef is set, explicitly compare the K8s-sourced desired
	// secret against Keycloak's current one so a secret-only drift (e.g. a
	// rotated Vault value, or a client whose other fields already matched
	// when this field was introduced) actually triggers Update().
	if upToDate {
		if writeRef := cr.Spec.ForProvider.WriteToSecretRef; writeRef != nil {
			desiredSecret, err := e.readSecretFromK8s(ctx, writeRef)
			if err == nil && desiredSecret != "" {
				currentSecret, err := e.client.GetClientSecret(ctx, realmId, kcClient.ID)
				if err == nil && currentSecret != desiredSecret {
					upToDate = false
				}
			}
		}
	}

	// Keycloak only creates a service-account user for a client with service
	// accounts enabled; report it so group memberships can be bound by id.
	cr.Status.AtProvider.ServiceAccountUserID = ""
	if kcClient.ServiceAccountsEnabled {
		saUserID, err := e.client.GetClientServiceAccountUserID(ctx, realmId, kcClient.ID)
		if err != nil {
			return managed.ExternalObservation{}, errors.Wrap(err, "failed to read service-account user")
		}
		cr.Status.AtProvider.ServiceAccountUserID = saUserID
	}

	return managed.ExternalObservation{
		ResourceExists:   true,
		ResourceUpToDate: upToDate,
	}, nil
}

// clientUpToDate returns true when the desired spec matches the live Keycloak state.
func clientUpToDate(desired *openidclientv1beta1.ClientParameters, actual *clients.ClientRepresentation) bool {
	return clientFlagsUpToDate(desired, actual) && clientURLsUpToDate(desired, actual)
}

func boolChanged(desired *bool, actual bool) bool {
	return desired != nil && *desired != actual
}

func clientFlagsUpToDate(desired *openidclientv1beta1.ClientParameters, actual *clients.ClientRepresentation) bool {
	flags := []struct {
		desired *bool
		actual  bool
	}{
		{desired.Enabled, actual.Enabled},
		{desired.StandardFlowEnabled, actual.StandardFlowEnabled},
		{desired.ImplicitFlowEnabled, actual.ImplicitFlowEnabled},
		{desired.DirectAccessGrantsEnabled, actual.DirectAccessGrantsEnabled},
		{desired.ServiceAccountsEnabled, actual.ServiceAccountsEnabled},
		{desired.PublicClient, actual.PublicClient},
		{desired.BearerOnly, actual.BearerOnly},
		{desired.ConsentRequired, actual.ConsentRequired},
		{desired.FullScopeAllowed, actual.FullScopeAllowed},
		{desired.AlwaysDisplayInConsole, actual.AlwaysDisplayInConsole},
	}
	for _, f := range flags {
		if boolChanged(f.desired, f.actual) {
			return false
		}
	}
	// Check fields that are now pointers
	if pointerBoolChanged(desired.FrontchannelLogoutEnabled, actual.FrontchannelLogoutEnabled) {
		return false
	}
	if pointerBoolChanged(desired.BackchannelLogoutSessionRequired, actual.BackchannelLogoutSessionRequired) {
		return false
	}
	if pointerBoolChanged(desired.BackchannelLogoutRevokeOfflineSessions, actual.BackchannelLogoutRevokeOfflineSessions) {
		return false
	}
	if pointerBoolChanged(desired.AuthorizationServicesEnabled, actual.AuthorizationServicesEnabled) {
		return false
	}
	if pointerBoolChanged(desired.OAuth2DeviceAuthorizationGrantEnabled, actual.OAuth2DeviceAuthorizationGrantEnabled) {
		return false
	}
	if pointerBoolChanged(desired.StandardTokenExchangeEnabled, actual.StandardTokenExchangeEnabled) {
		return false
	}
	if pointerBoolChanged(desired.UseRefreshTokens, actual.UseRefreshTokens) {
		return false
	}
	return true
}

func stringChanged(desired *string, actual string) bool {
	return desired != nil && *desired != actual
}

func pointerStringChanged(desired, actual *string) bool {
	// If desired is nil, we don't want to change anything - treat as up to date
	if desired == nil {
		return false
	}
	// If actual is nil, treat as empty string
	actualVal := ""
	if actual != nil {
		actualVal = *actual
	}
	return *desired != actualVal
}

func clientURLsUpToDate(desired *openidclientv1beta1.ClientParameters, actual *clients.ClientRepresentation) bool {
	fields := []struct {
		desired *string
		actual  string
	}{
		{desired.RootUrl, actual.RootURL},
		{desired.HomeUrl, actual.HomeURL},
		{desired.BaseUrl, actual.BaseURL},
		{desired.AdminUrl, actual.AdminURL},
		{desired.Protocol, actual.Protocol},
		{desired.BackchannelLogoutUrl, actual.BackchannelLogoutURL},
		{desired.PkceCodeChallengeMethod, actual.PkceCodeChallengeMethod},
		{desired.ClientSessionIdleTimeout, actual.ClientSessionIdleTimeout},
		{desired.ClientSessionMaxLifespan, actual.ClientSessionMaxLifespan},
		{desired.ClientOfflineSessionIdleTimeout, actual.ClientOfflineSessionIdleTimeout},
		{desired.ClientOfflineSessionMaxLifespan, actual.ClientOfflineSessionMaxLifespan},
	}
	for _, f := range fields {
		if stringChanged(f.desired, f.actual) {
			return false
		}
	}
	// Check FrontchannelLogoutUrl separately since it's a pointer now
	if pointerStringChanged(desired.FrontchannelLogoutUrl, actual.FrontchannelLogoutURL) {
		return false
	}
	if desired.ValidRedirectUris != nil && !stringSlicesEqual(desired.ValidRedirectUris, actual.ValidRedirectURIs) {
		return false
	}
	if desired.WebOrigins != nil && !stringSlicesEqual(desired.WebOrigins, actual.WebOrigins) {
		return false
	}
	return true
}

func stringSlicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	seen := make(map[string]int, len(a))
	for _, v := range a {
		seen[v]++
	}
	for _, v := range b {
		seen[v]--
		if seen[v] < 0 {
			return false
		}
	}
	return true
}

func (e *external) Create(ctx context.Context, mg resource.Managed) (managed.ExternalCreation, error) {
	_, span := tracing.StartSpan(ctx, "client.create",
		tracing.SpanAttrs("Client", mg.GetName(), "create")...)
	defer span.End()

	cr, ok := mg.(*openidclientv1beta1.Client)
	if !ok {
		return managed.ExternalCreation{}, errors.New(errNotClient)
	}

	realmId := ""
	if cr.Spec.ForProvider.RealmId != nil {
		realmId = *cr.Spec.ForProvider.RealmId
	}
	if realmId == "" {
		return managed.ExternalCreation{}, errors.New("realmId is required")
	}

	// Validate mutual exclusivity of WriteToSecretRef and ReadFromSecretRef
	// Handle deprecated ClientSecretSecretRef as ReadFromSecretRef
	writeRef := cr.Spec.ForProvider.WriteToSecretRef
	readRef := cr.Spec.ForProvider.ReadFromSecretRef
	deprecatedRef := cr.Spec.ForProvider.ClientSecretSecretRef

	hasWrite := writeRef != nil
	hasRead := readRef != nil
	hasDeprecated := deprecatedRef != nil

	if hasWrite && (hasRead || hasDeprecated) {
		return managed.ExternalCreation{}, errors.New("WriteToSecretRef and ReadFromSecretRef cannot both be set")
	}

	// Determine the target secret ref for reading (new or deprecated)
	targetReadRef := readRef
	if targetReadRef == nil && hasDeprecated {
		targetReadRef = deprecatedRef
	}

	rep := clientParamsToRepresentation(&cr.Spec.ForProvider)

	// If WriteToSecretRef is set, read the desired secret from K8s and set it
	// directly on the representation sent to Keycloak's client-create call.
	// Keycloak's dedicated /client-secret sub-resource only supports GET
	// (read current) and POST (regenerate a random one) - it returns 404 on
	// PUT, so a custom secret value can only be set via the full client
	// representation (create or update), never through that endpoint.
	if hasWrite {
		secret, err := e.readSecretFromK8s(ctx, writeRef)
		if err != nil {
			return managed.ExternalCreation{}, errors.Wrap(err, "cannot read secret from K8s for WriteToSecretRef")
		}
		rep.Secret = secret
		klog.V(2).InfoS("using secret from K8s for client creation", "client", cr.Spec.ForProvider.ClientId, "secret_ref", writeRef.Name)
	}

	created, err := e.client.CreateClient(ctx, realmId, rep)
	if err != nil {
		return managed.ExternalCreation{}, errors.Wrap(err, errCreateClient)
	}

	cr.Status.SetConditions(xpv1.Creating().WithMessage("creating Keycloak client"))

	details := managed.ConnectionDetails{
		"client_id": []byte(cr.Spec.ForProvider.ClientId),
	}

	// If ReadFromSecretRef (or deprecated) is set, read from Keycloak and sync to K8s
	if targetReadRef != nil && created != nil && created.ID != "" {
		secretValue, err := e.client.GetClientSecret(ctx, realmId, created.ID)
		if err != nil {
			return managed.ExternalCreation{}, errors.Wrap(err, "cannot fetch client secret from Keycloak")
		}
		details["client_secret"] = []byte(secretValue)
		klog.V(2).InfoS("writing client secret to K8s", "client", cr.Spec.ForProvider.ClientId, "secret_ref", targetReadRef.Name)
		if err := e.writeClientSecret(ctx, targetReadRef, secretValue); err != nil {
			return managed.ExternalCreation{}, errors.Wrap(err, "cannot write client secret to K8s")
		}
	}

	return managed.ExternalCreation{ConnectionDetails: details}, nil
}

func (e *external) readSecretFromK8s(ctx context.Context, ref *openidclientv1beta1.SecretRef) (string, error) {
	secret := &corev1.Secret{}
	nn := types.NamespacedName{Name: ref.Name, Namespace: ref.Namespace}
	if err := e.kube.Get(ctx, nn, secret); err != nil {
		return "", errors.Wrapf(err, "cannot read secret %s/%s", ref.Namespace, ref.Name)
	}
	if secret.Data == nil {
		return "", errors.Errorf("secret %s/%s has no data", ref.Namespace, ref.Name)
	}
	value, ok := secret.Data[ref.Key]
	if !ok {
		return "", errors.Errorf("secret %s/%s has no key %q", ref.Namespace, ref.Name, ref.Key)
	}
	return string(value), nil
}

func (e *external) writeClientSecret(ctx context.Context, ref *openidclientv1beta1.SecretRef, secretValue string) error {
	secret := &corev1.Secret{}
	nn := types.NamespacedName{Name: ref.Name, Namespace: ref.Namespace}
	if err := e.kube.Get(ctx, nn, secret); err != nil {
		if client.IgnoreNotFound(err) != nil {
			return errors.Wrap(err, "cannot get target secret")
		}
		secret = &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: ref.Name, Namespace: ref.Namespace},
			Data:       map[string][]byte{ref.Key: []byte(secretValue)},
		}
		return errors.Wrap(e.kube.Create(ctx, secret), "cannot create target secret")
	}
	if secret.Data == nil {
		secret.Data = make(map[string][]byte)
	}
	secret.Data[ref.Key] = []byte(secretValue)
	return errors.Wrap(e.kube.Update(ctx, secret), "cannot update target secret")
}

func (e *external) Update(ctx context.Context, mg resource.Managed) (managed.ExternalUpdate, error) {
	_, span := tracing.StartSpan(ctx, "client.update",
		tracing.SpanAttrs("Client", mg.GetName(), "update")...)
	defer span.End()

	cr, ok := mg.(*openidclientv1beta1.Client)
	if !ok {
		return managed.ExternalUpdate{}, errors.New(errNotClient)
	}

	realmId := ""
	if cr.Spec.ForProvider.RealmId != nil {
		realmId = *cr.Spec.ForProvider.RealmId
	}
	if realmId == "" {
		return managed.ExternalUpdate{}, errors.New("realmId is required")
	}

	existing, err := e.client.GetClient(ctx, realmId, cr.Spec.ForProvider.ClientId)
	if err != nil {
		return managed.ExternalUpdate{}, errors.Wrap(err, errGetClient)
	}
	if existing == nil {
		return managed.ExternalUpdate{}, errors.New(errClientNotFound)
	}

	rep := clientParamsToRepresentation(&cr.Spec.ForProvider)
	rep.ID = existing.ID

	// WriteToSecretRef: the K8s secret is authoritative (e.g. sourced from
	// Vault via ExternalSecret) - push its current value into Keycloak on
	// every update so a rotated Vault secret propagates. Set it directly on
	// the representation sent to UpdateClient: Keycloak's dedicated
	// /client-secret sub-resource only supports GET (read current) and POST
	// (regenerate a random one) - it returns 404 on PUT, so a custom secret
	// value can only be set via the full client representation.
	if writeRef := cr.Spec.ForProvider.WriteToSecretRef; writeRef != nil {
		desiredSecret, err := e.readSecretFromK8s(ctx, writeRef)
		if err != nil {
			klog.V(2).InfoS("failed to read secret from K8s during update", "client", cr.Spec.ForProvider.ClientId, "error", err)
		} else if desiredSecret != "" {
			rep.Secret = desiredSecret
		}
	}

	if err := e.client.UpdateClient(ctx, realmId, rep); err != nil {
		return managed.ExternalUpdate{}, errors.Wrap(err, errUpdateClient)
	}

	// Refresh the client secret on each update to ensure K8s secret is up to date
	// Handle ReadFromSecretRef (new) and deprecated ClientSecretSecretRef
	readRef := cr.Spec.ForProvider.ReadFromSecretRef
	if readRef == nil {
		readRef = cr.Spec.ForProvider.ClientSecretSecretRef
	}

	if readRef != nil {
		secretValue, err := e.client.GetClientSecret(ctx, realmId, existing.ID)
		if err != nil {
			klog.V(2).InfoS("failed to get client secret during update", "client", cr.Spec.ForProvider.ClientId, "error", err)
		} else if secretValue != "" {
			if err := e.writeClientSecret(ctx, readRef, secretValue); err != nil {
				klog.V(2).InfoS("failed to write client secret during update", "client", cr.Spec.ForProvider.ClientId, "error", err)
			} else {
				klog.V(2).InfoS("successfully refreshed client secret during update", "client", cr.Spec.ForProvider.ClientId)
			}
		}
	}

	return managed.ExternalUpdate{}, nil
}

func (e *external) Disconnect(_ context.Context) error { return nil }

func (e *external) Delete(ctx context.Context, mg resource.Managed) (managed.ExternalDelete, error) {
	_, span := tracing.StartSpan(ctx, "client.delete",
		tracing.SpanAttrs("Client", mg.GetName(), "delete")...)
	defer span.End()

	cr, ok := mg.(*openidclientv1beta1.Client)
	if !ok {
		return managed.ExternalDelete{}, errors.New(errNotClient)
	}

	realmId := ""
	if cr.Spec.ForProvider.RealmId != nil {
		realmId = *cr.Spec.ForProvider.RealmId
	}
	if realmId == "" {
		return managed.ExternalDelete{}, errors.New("realmId is required")
	}

	existing, err := e.client.GetClient(ctx, realmId, cr.Spec.ForProvider.ClientId)
	if err != nil {
		return managed.ExternalDelete{}, errors.Wrap(err, errGetClient)
	}
	if existing == nil {
		return managed.ExternalDelete{}, nil
	}

	err = e.client.DeleteClient(ctx, realmId, existing.ID)
	if err != nil && !strings.Contains(err.Error(), "404") {
		return managed.ExternalDelete{}, errors.Wrap(err, errDeleteClient)
	}

	cr.Status.SetConditions(xpv1.Deleting().WithMessage("deleting Keycloak client"))
	return managed.ExternalDelete{}, nil
}

// clientParamsToRepresentation maps CR parameters to a Keycloak API representation.
func clientParamsToRepresentation(p *openidclientv1beta1.ClientParameters) *clients.ClientRepresentation {
	rep := &clients.ClientRepresentation{
		ClientID:                               p.ClientId,
		Enabled:                                boolVal(p.Enabled, true),
		StandardFlowEnabled:                    boolVal(p.StandardFlowEnabled, false),
		ImplicitFlowEnabled:                    boolVal(p.ImplicitFlowEnabled, false),
		DirectAccessGrantsEnabled:              boolVal(p.DirectAccessGrantsEnabled, false),
		ServiceAccountsEnabled:                 boolVal(p.ServiceAccountsEnabled, false),
		PublicClient:                           boolVal(p.PublicClient, false),
		BearerOnly:                             boolVal(p.BearerOnly, false),
		ConsentRequired:                        boolVal(p.ConsentRequired, false),
		FullScopeAllowed:                       boolVal(p.FullScopeAllowed, false),
		AlwaysDisplayInConsole:                 boolVal(p.AlwaysDisplayInConsole, false),
		FrontchannelLogoutEnabled:              p.FrontchannelLogoutEnabled,
		BackchannelLogoutSessionRequired:       p.BackchannelLogoutSessionRequired,
		BackchannelLogoutRevokeOfflineSessions: p.BackchannelLogoutRevokeOfflineSessions,
		AuthorizationServicesEnabled:           p.AuthorizationServicesEnabled,
		OAuth2DeviceAuthorizationGrantEnabled:  p.OAuth2DeviceAuthorizationGrantEnabled,
		StandardTokenExchangeEnabled:           p.StandardTokenExchangeEnabled,
		UseRefreshTokens:                       p.UseRefreshTokens,
	}
	setClientStrings(rep, p)
	setClientSlices(rep, p)
	return rep
}

func setClientStrings(rep *clients.ClientRepresentation, p *openidclientv1beta1.ClientParameters) {
	stringFields := []struct {
		source *string
		target *string
	}{
		{p.Name, &rep.Name},
		{p.Description, &rep.Description},
		{p.RootUrl, &rep.RootURL},
		{p.HomeUrl, &rep.HomeURL},
		{p.BaseUrl, &rep.BaseURL},
		{p.AdminUrl, &rep.AdminURL},
		{p.Protocol, &rep.Protocol},
		{p.PkceCodeChallengeMethod, &rep.PkceCodeChallengeMethod},
		{p.ClientSessionIdleTimeout, &rep.ClientSessionIdleTimeout},
		{p.ClientSessionMaxLifespan, &rep.ClientSessionMaxLifespan},
		{p.ClientOfflineSessionIdleTimeout, &rep.ClientOfflineSessionIdleTimeout},
		{p.ClientOfflineSessionMaxLifespan, &rep.ClientOfflineSessionMaxLifespan},
		{p.BackchannelLogoutUrl, &rep.BackchannelLogoutURL},
	}
	for _, f := range stringFields {
		if f.source != nil {
			*f.target = *f.source
		}
	}
	// Handle FrontchannelLogoutUrl specially - it's a pointer now
	if p.FrontchannelLogoutUrl != nil {
		rep.FrontchannelLogoutURL = p.FrontchannelLogoutUrl
	} else {
		rep.FrontchannelLogoutURL = nil
	}
}

func setClientSlices(rep *clients.ClientRepresentation, p *openidclientv1beta1.ClientParameters) {
	if p.ValidRedirectUris != nil {
		rep.ValidRedirectURIs = p.ValidRedirectUris
	}
	if p.WebOrigins != nil {
		rep.WebOrigins = p.WebOrigins
	}
}

func boolVal(p *bool, def bool) bool {
	if p == nil {
		return def
	}
	return *p
}

func pointerBoolChanged(desired, actual *bool) bool {
	// If desired is nil, we don't want to change anything - treat as up to date
	if desired == nil {
		return false
	}
	// If actual is nil, treat as false
	actualVal := false
	if actual != nil {
		actualVal = *actual
	}
	return *desired != actualVal
}
