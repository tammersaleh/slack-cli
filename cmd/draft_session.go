package cmd

import (
	"context"

	"github.com/tammersaleh/slack-cli/internal/api"
	"github.com/tammersaleh/slack-cli/internal/resolve"
)

// draftSession shares the client and timeout between mention lookup and the
// draft write. Initialize both lazily so local validation and preview can run
// without credentials and the timeout starts after reading stdin.
type draftSession struct {
	cli      *CLI
	client   *api.Client
	resolver *resolve.Resolver
	ctx      context.Context
	cancel   context.CancelFunc
}

func (s *draftSession) open() (*api.Client, error) {
	if s.client != nil {
		return s.client, nil
	}
	client, err := s.cli.NewSessionClient()
	if err != nil {
		return nil, err
	}
	s.client = client
	return client, nil
}

func (s *draftSession) context() context.Context {
	if s.ctx == nil {
		s.ctx, s.cancel = s.cli.Context()
	}
	return s.ctx
}

func (s *draftSession) close() {
	if s.cancel != nil {
		s.cancel()
	}
}

func (s *draftSession) mentionLookup(preview bool) func(string) (string, error) {
	if preview {
		return nil
	}
	return func(handle string) (string, error) {
		if s.resolver == nil {
			client, err := s.open()
			if err != nil {
				return "", err
			}
			s.resolver = s.cli.newResolver(client)
		}
		id, err := s.resolver.ResolveUserHandle(s.context(), handle)
		if err != nil {
			return "", s.cli.userResolveError("@"+handle, err)
		}
		return id, nil
	}
}
