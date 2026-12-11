package types

import (
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestValidateObjectName(t *testing.T) {
	tests := []struct {
		name     string
		objName  string
		genName  string
		wantErrs []string
	}{
		{
			name:    "valid lowercase name",
			objName: "bm1211-npb",
		},
		{
			name:    "valid subdomain with dots",
			objName: "bm1211.npb.example-1",
		},
		{
			name:    "uppercase letter rejected",
			objName: "bm1211-npB",
			wantErrs: []string{
				`metadata.name: Invalid value: "bm1211-npB"`,
				"lowercase RFC 1123 subdomain",
			},
		},
		{
			name:    "underscore rejected",
			objName: "bad_name",
			wantErrs: []string{
				`metadata.name: Invalid value: "bad_name"`,
			},
		},
		{
			name:    "leading hyphen rejected",
			objName: "-leading",
			wantErrs: []string{
				`metadata.name: Invalid value: "-leading"`,
			},
		},
		{
			name:    "trailing hyphen rejected",
			objName: "trailing-",
			wantErrs: []string{
				`metadata.name: Invalid value: "trailing-"`,
			},
		},
		{
			name:    "empty name allowed for generateName flow",
			objName: "",
		},
		{
			name:    "generateName with trailing hyphen allowed",
			objName: "",
			genName: "prefix-",
		},
		{
			name:    "generateName uppercase rejected",
			objName: "",
			genName: "Prefix-",
			wantErrs: []string{
				`metadata.generateName: Invalid value: "Prefix-"`,
			},
		},
		{
			name:    "name exceeding 253 characters rejected",
			objName: strings.Repeat("a", 251) + ".b1",
			wantErrs: []string{
				"must be no more than 253 characters",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			obj := metav1.ObjectMeta{}
			if tt.objName != "" {
				obj.Name = tt.objName
			}
			if tt.genName != "" {
				obj.GenerateName = tt.genName
			}

			errs := ValidateObjectName(&obj)
			agg := errs.ToAggregate()
			if len(tt.wantErrs) == 0 {
				if agg != nil {
					t.Fatalf("expected no errors, got %s", agg)
				}
				return
			}
			if agg == nil {
				t.Fatalf("expected %d error(s), got none", len(tt.wantErrs))
			}
			got := agg.Error()
			for _, want := range tt.wantErrs {
				if !strings.Contains(got, want) {
					t.Errorf("expected error containing %q, got: %s", want, got)
				}
			}
		})
	}
}
