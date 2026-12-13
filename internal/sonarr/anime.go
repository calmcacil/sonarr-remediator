package sonarr

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

type SeasonEpisode struct {
	Episode
	SeasonNumber int       `json:"seasonNumber"`
	Number       int       `json:"episodeNumber"`
	AirDate      time.Time `json:"airDateUtc"`
	LastSearch   time.Time `json:"lastSearchTime"`
}

type SeasonEvidence struct {
	Episodes  []SeasonEpisode
	Queue     []QueueRow
	Grabbed   map[int]bool
	Searching map[int]bool
}

func (c *Client) AnimeSeason(ctx context.Context, id, season int) (SeasonEvidence, error) {
	var result SeasonEvidence
	if c.api != apiV5 {
		return result, errors.New("anime season search requires Sonarr v5")
	}
	seriesID := strconv.Itoa(id)
	var series struct {
		Series
		Seasons []struct {
			Number     int  `json:"seasonNumber"`
			Monitored  bool `json:"monitored"`
			Statistics struct {
				Total int `json:"totalEpisodeCount"`
			} `json:"statistics"`
		} `json:"seasons"`
	}
	if err := c.request(ctx, "GET", "series/"+seriesID, nil, nil, &series); err != nil {
		return result, err
	}
	if series.ID != id || series.SeriesType != "anime" || series.Monitored == nil || !*series.Monitored {
		return result, errors.New("selection must be a monitored anime series")
	}
	total := 0
	for _, s := range series.Seasons {
		if s.Number == season {
			if total != 0 || !s.Monitored || s.Statistics.Total <= 0 {
				return result, errors.New("invalid or unmonitored anime season")
			}
			total = s.Statistics.Total
		}
	}
	if total == 0 || total > 1000 {
		return result, errors.New("select an existing season with 1 to 1000 episodes")
	}
	q := url.Values{"seriesId": {seriesID}, "seasonNumber": {strconv.Itoa(season)}}
	if err := c.request(ctx, "GET", "episode", q, nil, &result.Episodes); err != nil {
		return result, err
	}
	if len(result.Episodes) != total {
		return result, errors.New("incomplete season membership")
	}
	ids, numbers := map[int]bool{}, map[int]bool{}
	for _, ep := range result.Episodes {
		if ep.SeriesID != id || ep.SeasonNumber != season || ep.ID <= 0 || ep.Number <= 0 || ids[ep.ID] || numbers[ep.Number] || ep.Monitored == nil || ep.HasFile == nil || ep.EpisodeFileID == nil || *ep.EpisodeFileID < 0 || *ep.HasFile != (*ep.EpisodeFileID > 0) {
			return result, errors.New("incomplete or conflicting season episode data")
		}
		ids[ep.ID], numbers[ep.Number] = true, true
	}
	slices.SortFunc(result.Episodes, func(a, b SeasonEpisode) int { return a.Number - b.Number })
	history, err := pages(ctx, c, "history", url.Values{"seriesIds": {seriesID}, "sortKey": {"date"}, "sortDirection": {"descending"}}, 100, func(h History) int { return h.ID })
	if err != nil {
		return result, err
	}
	result.Grabbed = map[int]bool{}
	for _, event := range history {
		if event.SeriesID != id || event.EventType == "" || (event.EventType == "grabbed" && event.EpisodeID <= 0) {
			return result, errors.New("ambiguous series history")
		}
		if event.EventType == "grabbed" {
			result.Grabbed[event.EpisodeID] = true
		}
	}
	result.Searching, err = c.searchingEpisodes(ctx, id, season)
	if err != nil {
		return result, err
	}
	result.Queue, err = c.Queue(ctx)
	return result, err
}

func (c *Client) searchingEpisodes(ctx context.Context, id, season int) (map[int]bool, error) {
	var commands []struct {
		Command
		Body struct {
			SeriesID   int   `json:"seriesId"`
			Season     int   `json:"seasonNumber"`
			EpisodeIDs []int `json:"episodeIds"`
		} `json:"body"`
	}
	if err := c.request(ctx, "GET", "command", nil, nil, &commands); err != nil {
		return nil, err
	}
	busy := map[int]bool{}
	for _, cmd := range commands {
		if cmd.ID <= 0 || cmd.Name == "" || cmd.Status == "" {
			return nil, errors.New("incomplete command evidence")
		}
		if cmd.Name == "EpisodeSearch" {
			if len(cmd.Body.EpisodeIDs) == 0 {
				return nil, errors.New("unknown episode search coverage")
			}
			for _, eid := range cmd.Body.EpisodeIDs {
				if eid <= 0 {
					return nil, errors.New("invalid episode search target")
				}
				busy[eid] = true
			}
		} else if strings.HasSuffix(cmd.Name, "Search") && cmd.Status != "completed" && (cmd.Body.SeriesID == 0 || cmd.Body.SeriesID == id) && (cmd.Body.Season == 0 || cmd.Body.Season == season) {
			return nil, errors.New("overlapping or unsuccessful Sonarr search; retry after it clears")
		}
	}
	return busy, nil
}
