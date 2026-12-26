/*
 * SPDX-FileCopyrightText: The jaas Authors
 * SPDX-License-Identifier: 0BSD
 */

package main

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/yaml"

	jaasv1 "github.com/metio/jaas/api/v1"
)

const fluxSourceGroup = "source.toolkit.fluxcd.io"

type exampleSnippet struct {
	file string
	jaasv1.JsonnetSnippet
}

// exampleManifests holds the documents of the operator examples that decide
// what a snippet's tenant ServiceAccount may do.
type exampleManifests struct {
	roles    []rbacv1.Role
	bindings []rbacv1.RoleBinding
	snippets []exampleSnippet
}

func (m *exampleManifests) load(t *testing.T, path string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	reader := yaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(raw)))
	for {
		doc, err := reader.Read()
		if errors.Is(err, io.EOF) {
			return
		}
		if err != nil {
			t.Fatalf("split %s: %v", path, err)
		}
		decode := func(into any) {
			t.Helper()
			if err := yaml.Unmarshal(doc, into); err != nil {
				t.Fatalf("decode a document of %s: %v", path, err)
			}
		}
		var meta metav1.TypeMeta
		decode(&meta)
		switch meta.Kind {
		case "Role":
			var role rbacv1.Role
			decode(&role)
			m.roles = append(m.roles, role)
		case "RoleBinding":
			var binding rbacv1.RoleBinding
			decode(&binding)
			m.bindings = append(m.bindings, binding)
		case "JsonnetSnippet":
			snip := exampleSnippet{file: path}
			decode(&snip.JsonnetSnippet)
			m.snippets = append(m.snippets, snip)
		}
	}
}

// tenantRules unions the rules of every Role bound to the ServiceAccount in its
// own namespace. A binding that leaves the examples fails the test: they have
// to work when applied on their own.
func (m *exampleManifests) tenantRules(t *testing.T, namespace, serviceAccount string) []rbacv1.PolicyRule {
	t.Helper()
	var rules []rbacv1.PolicyRule
	for _, binding := range m.bindings {
		bound := binding.Namespace == namespace && slices.ContainsFunc(binding.Subjects, func(s rbacv1.Subject) bool {
			return s.Kind == rbacv1.ServiceAccountKind && s.Name == serviceAccount &&
				(s.Namespace == "" || s.Namespace == namespace)
		})
		if !bound {
			continue
		}
		role := slices.IndexFunc(m.roles, func(r rbacv1.Role) bool {
			return binding.RoleRef.Kind == "Role" && r.Namespace == namespace && r.Name == binding.RoleRef.Name
		})
		if role < 0 {
			t.Errorf("RoleBinding %s/%s references %s %q, which no example defines",
				namespace, binding.Name, binding.RoleRef.Kind, binding.RoleRef.Name)
			continue
		}
		rules = append(rules, m.roles[role].Rules...)
	}
	return rules
}

func allows(rules []rbacv1.PolicyRule, group, resource, verb string) bool {
	matches := func(granted []string, want string) bool {
		return slices.Contains(granted, "*") || slices.Contains(granted, want)
	}
	return slices.ContainsFunc(rules, func(r rbacv1.PolicyRule) bool {
		// A rule limited to named objects never covers create.
		return len(r.ResourceNames) == 0 &&
			matches(r.APIGroups, group) && matches(r.Resources, resource) && matches(r.Verbs, verb)
	})
}

// TestExamples_TenantRolesGrantPublisherVerbs checks that each example grants
// its tenant ServiceAccount every verb the operator uses while impersonating
// it. The envtest harness skips impersonation, so no reconcile test sees a
// missing grant.
func TestExamples_TenantRolesGrantPublisherVerbs(t *testing.T) {
	var files []string
	for _, pattern := range []string{"examples/operator/*.yaml", "examples/full-stack/*.yaml"} {
		found, err := filepath.Glob(pattern)
		if err != nil {
			t.Fatalf("glob %s: %v", pattern, err)
		}
		files = append(files, found...)
	}
	if len(files) < 6 {
		t.Fatalf("found %d example manifests, want at least 6: %v", len(files), files)
	}
	var manifests exampleManifests
	for _, file := range files {
		manifests.load(t, file)
	}
	if len(manifests.snippets) == 0 {
		t.Fatal("the example manifests hold no JsonnetSnippet")
	}

	sourceResources := map[string]string{
		"GitRepository":    "gitrepositories",
		"OCIRepository":    "ocirepositories",
		"Bucket":           "buckets",
		"ExternalArtifact": "externalartifacts",
	}

	type grant struct{ group, resource, verb string }
	for _, snip := range manifests.snippets {
		serviceAccount := snip.Spec.ServiceAccountName
		if serviceAccount == "" {
			t.Errorf("%s: snippet %s/%s names no serviceAccountName", snip.file, snip.Namespace, snip.Name)
			continue
		}

		required := []grant{
			// Publisher.Publish upserts with CreateOrUpdate: a get, then a
			// create or an update.
			{fluxSourceGroup, "externalartifacts", "get"},
			{fluxSourceGroup, "externalartifacts", "create"},
			{fluxSourceGroup, "externalartifacts", "update"},
			// Publisher.writeStatus goes through the Flux patch helper, which
			// patches only the status subresource, since only status fields
			// change there.
			{fluxSourceGroup, "externalartifacts/status", "patch"},
			// Part of the documented tenant Role; publishing works without it.
			{fluxSourceGroup, "externalartifacts", "patch"},
			// Publisher.Withdraw deletes the artifact with the snippet.
			{fluxSourceGroup, "externalartifacts", "delete"},
		}
		if ref := snip.Spec.SourceRef; ref != nil {
			resource, ok := sourceResources[ref.Kind]
			if !ok {
				t.Errorf("%s: snippet %s/%s has unknown sourceRef.kind %q", snip.file, snip.Namespace, snip.Name, ref.Kind)
				continue
			}
			// Fetcher.Fetch reads the source CR.
			required = append(required, grant{fluxSourceGroup, resource, "get"})
		}
		if len(snip.Spec.Libraries) > 0 {
			// resolveLibraries reads each JsonnetLibrary.
			required = append(required, grant{jaasv1.GroupVersion.Group, "jsonnetlibraries", "get"})
		}

		rules := manifests.tenantRules(t, snip.Namespace, serviceAccount)
		for _, g := range required {
			if !allows(rules, g.group, g.resource, g.verb) {
				t.Errorf("%s: snippet %s/%s (SA %s) lacks %s on %s/%s",
					snip.file, snip.Namespace, snip.Name, serviceAccount, g.verb, g.group, g.resource)
			}
		}
	}
}
