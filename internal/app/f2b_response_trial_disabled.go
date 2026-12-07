//go:build !sluice_f2b_rust_response

package app

import (
	"context"
	"net/http"
)

func f2bRequestBase(context.Context) context.Context                      { return context.Background() }
func f2bBindRequest(ctx context.Context, _ *http.Request) context.Context { return ctx }
