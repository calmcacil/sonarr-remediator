package service

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/calmcacil/sonarr-remediator/internal/control"
	"github.com/calmcacil/sonarr-remediator/internal/policy"
	"github.com/calmcacil/sonarr-remediator/internal/sonarr"
	"github.com/calmcacil/sonarr-remediator/internal/state"
)

func (s *Service) animeSeason(ctx context.Context) error {
	id, season, err := control.ParseAnimeSeason(s.request.AnimeSeason)
	if err != nil {
		return err
	}
	if !policy.SeriesAllowed(s.Config, id) {
		return errors.New("selected series excluded by scope")
	}
	if len(s.Config.Scope.IncludeDownloadClients)+len(s.Config.Scope.ExcludeDownloadClients) != 0 {
		return errors.New("cannot enforce download client scope before Sonarr selects a release")
	}
	if _, err = s.Client.Version(ctx); err != nil {
		return err
	}
	read := func() (sonarr.SeasonEvidence, error) {
		data, err := s.Client.AnimeSeason(ctx, id, season)
		if err != nil {
			return data, err
		}
		for _, ep := range data.Episodes {
			if ep.AirDate.IsZero() || !ep.AirDate.Before(s.Now()) {
				return data, errors.New("season must be fully aired with known air dates")
			}
		}
		return data, nil
	}
	initial, err := read()
	if err != nil {
		return err
	}
	s.report.Budget = s.manualBudget()
	s.report.QueueRows = len(initial.Queue)
	remaining := s.report.Budget.Available
	for _, ep := range initial.Episodes {
		item := control.Item{Action: "anime_search", Episodes: []int{ep.ID}, MembershipComplete: true, Effects: []control.Effect{}, Disposition: "blocked"}
		item.Reason = s.animeBlock(initial, ep)
		if item.Reason == "" {
			if remaining == 0 {
				item.Reason = "cycle or rolling hour mutation budget exhausted"
			} else {
				remaining--
				item.Disposition, item.Reason = "would_search", "missing monitored episode in selected anime season"
			}
		}
		s.report.Items = append(s.report.Items, item)
	}
	if !s.request.Execute {
		return nil
	}
	defer s.logSummary()
	for index := range initial.Episodes {
		item := &s.report.Items[index]
		if item.Disposition != "would_search" {
			continue
		}
		fresh, err := read()
		if err != nil {
			return err
		}
		if !slices.EqualFunc(initial.Episodes, fresh.Episodes, func(a, b sonarr.SeasonEpisode) bool { return a.ID == b.ID && a.Number == b.Number }) {
			return errors.New("season membership changed before search")
		}
		if why := s.animeBlock(fresh, fresh.Episodes[index]); why != "" {
			item.Disposition, item.Reason = "blocked", why
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		d := policy.Decision{Kind: item.Action, SeriesIDs: []int{id}, EpisodeIDs: item.Episodes, Reason: item.Reason}
		idx, err := s.reserve(nil, d, s.Now(), nil)
		if err != nil {
			return err
		}
		a := &s.Store.Data.Attempts[idx]
		cmd, err := s.Client.Submit(ctx, sonarr.SearchCommand{Name: "EpisodeSearch", EpisodeIDs: item.Episodes})
		if err == nil && cmd.Name != "EpisodeSearch" {
			err = errors.New("unexpected episode search acknowledgement")
		}
		if err == nil {
			a.Ack, a.CommandID = true, cmd.ID
		}
		s.response(a, err)
		s.logMutation(a)
		item.Effects = append(item.Effects, state.Effect(*a))
		item.Disposition, item.Reason = a.Outcome, a.Reason
		if err := s.Store.Save(); err != nil {
			return err
		}
		if !a.Ack {
			break
		}
	}
	return nil
}

func (s *Service) animeBlock(data sonarr.SeasonEvidence, ep sonarr.SeasonEpisode) string {
	now := s.Now()
	switch {
	case !*ep.Monitored:
		return "episode not monitored"
	case *ep.HasFile:
		return "episode already has a file"
	case data.Grabbed[ep.ID]:
		return "grab recorded in Sonarr history"
	}
	for _, a := range s.Store.Data.Attempts {
		if !a.DryRun && a.Kind == "anime_search" && slices.Contains(a.Decision.EpisodeIDs, ep.ID) {
			return "anime search attempt already recorded"
		}
	}
	if data.Searching[ep.ID] || now.Sub(ep.LastSearch) < max(s.Config.Limits.EpisodeCooldown, 5*time.Minute) {
		return "recent or active episode search"
	}
	for _, row := range data.Queue {
		if row.EpisodeID == nil || *row.EpisodeID <= 0 || *row.EpisodeID == ep.ID {
			return "queued download or unknown queue coverage"
		}
	}
	for _, op := range s.Store.Data.Operations {
		if op.State != "finished" && slices.Contains(op.EpisodeIDs, ep.ID) {
			return "replacement search outstanding"
		}
	}
	return s.gate("", policy.Decision{Kind: "anime_search", EpisodeIDs: []int{ep.ID}}, now, 0)
}
