package controller

import "k8s.io/apimachinery/pkg/api/resource"

func ptrBool(b bool) *bool { return &b }

func mustQuantity(s string) resource.Quantity { return resource.MustParse(s) }
