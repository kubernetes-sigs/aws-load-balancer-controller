package core

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestFormatStringTokenForLog(t *testing.T) {
	stack := NewDefaultStack(StackID{Namespace: "namespace", Name: "name"})
	resWithStatus := NewFakeResource(stack, "Fake", "fulfilled", FakeResourceSpec{}, &FakeResourceStatus{FieldB: "sg-12345678"})
	resWithoutStatus := NewFakeResource(stack, "Fake", "pending", FakeResourceSpec{}, nil)

	ctx := context.Background()
	assert.Equal(t, "", FormatStringTokenForLog(ctx, nil))
	assert.Equal(t, "sg-literal", FormatStringTokenForLog(ctx, LiteralStringToken("sg-literal")))
	assert.Equal(t, "sg-12345678", FormatStringTokenForLog(ctx, resWithStatus.FieldB()))
	assert.Equal(t, "#/resources/Fake/pending/status/fieldB", FormatStringTokenForLog(ctx, resWithoutStatus.FieldB()))
}

func TestFormatStringTokensForLog(t *testing.T) {
	stack := NewDefaultStack(StackID{Namespace: "namespace", Name: "name"})
	resWithoutStatus := NewFakeResource(stack, "Fake", "pending", FakeResourceSpec{}, nil)

	ctx := context.Background()
	assert.Equal(t, []string{}, FormatStringTokensForLog(ctx, nil))
	got := FormatStringTokensForLog(ctx, []StringToken{
		resWithoutStatus.FieldB(),
		nil,
		LiteralStringToken("sg-backend"),
	})
	assert.Equal(t, []string{
		"#/resources/Fake/pending/status/fieldB",
		"sg-backend",
	}, got)
}
