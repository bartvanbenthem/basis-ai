package main

import "testing"

func TestShareControlPlane(t *testing.T) {
	object := func(loc string, manifest map[string]any, copyFrom string) map[string]any {
		spec := map[string]any{
			"providerConfigRef": map[string]any{"kind": "ClusterProviderConfig", "name": loc},
			"forProvider":       map[string]any{"manifest": manifest},
		}
		if copyFrom != "" {
			spec["references"] = []any{map[string]any{"patchesFrom": map[string]any{
				"apiVersion": "v1", "kind": "Secret", "namespace": "demo", "name": copyFrom, "fieldPath": "data"}}}
		}
		return map[string]any{"apiVersion": "kubernetes.m.crossplane.io/v1alpha1", "kind": "Object",
			"metadata": map[string]any{"name": "x", "namespace": "demo"}, "spec": spec}
	}
	secret := func(name string) map[string]any {
		return map[string]any{"apiVersion": "v1", "kind": "Secret", "metadata": map[string]any{"name": name, "namespace": "demo"}}
	}
	policies := func(r composedResource) any {
		return r.object.(map[string]any)["spec"].(map[string]any)["managementPolicies"]
	}

	t.Run("a location elsewhere keeps its objects", func(t *testing.T) {
		res := map[string]composedResource{
			"keys":      {object: secret("llm-keys")},
			"site-keys": {object: object("dc-a", secret("llm-keys"), "llm-keys")},
		}
		shareControlPlane(res, map[string]bool{"si-ske-demo": true}, "demo")
		if p := policies(res["site-keys"]); p != nil {
			t.Errorf("managementPolicies %v, want none", p)
		}
	})

	t.Run("in the control plane, duplicates and self-copies are observed only", func(t *testing.T) {
		ns := map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": "demo"}}
		res := map[string]composedResource{
			"namespace":          {object: ns, ready: true},
			"location-namespace": {object: object("si-ske-demo", ns, ""), ready: true},
			"site-copy":          {object: object("si-ske-demo", secret("db-credentials"), "db-credentials")},
			"site-renamed-copy":  {object: object("si-ske-demo", secret("orders-backup-s3"), "backup-s3-si-ske-demo")},
			"site-config":        {object: object("si-ske-demo", map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"name": "cfg"}}, "")},
		}
		shareControlPlane(res, map[string]bool{"si-ske-demo": true}, "")
		for _, k := range []string{"location-namespace", "site-copy"} {
			p, _ := policies(res[k]).([]any)
			if len(p) != 1 || p[0] != "Observe" {
				t.Errorf("%s: managementPolicies %v, want [Observe]", k, p)
			}
			if _, ok := res[k].object.(map[string]any)["spec"].(map[string]any)["references"]; ok {
				t.Errorf("%s keeps its references", k)
			}
		}
		if !res["location-namespace"].ready {
			t.Errorf("readiness lost")
		}
		for _, k := range []string{"site-renamed-copy", "site-config"} {
			if p := policies(res[k]); p != nil {
				t.Errorf("%s: managementPolicies %v, want none", k, p)
			}
		}
	})
}
