package policycompiler

import (
	"fmt"
	"testing"

	"envkernel.io/kernel/api/v1alpha1"
)

func BenchmarkCompilePolicy(b *testing.B) {
	sizes := []int{0, 1, 20, 64}
	for _, n := range sizes {
		in := sampleCompileInput()
		forbid := make([]string, n)
		for i := 0; i < n; i++ {
			forbid[i] = fmt.Sprintf("restricted/dir-%d/", i)
		}
		in.ToolGrant.Spec.Conditions = &v1alpha1.ToolGrantConditions{
			Environments:    []string{"prod"},
			RequireApproval: boolPtr(true),
			MaxFilesChanged: int64Ptr(5),
			ForbidPaths:     forbid,
			AllowedPaths:    []string{"config/", "app/"},
		}
		b.Run(fmt.Sprintf("forbidPaths=%d", n), func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := Compile(in); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
