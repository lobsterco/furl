package hub

import (
	"context"
	"fmt"
	"html"
	"image/color"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/lobsterco/furl/internal/hub/db"
	"github.com/lobsterco/furl/internal/manifest"
)

// --- Public PR OpenGraph PNG Cards (/og/r/{owner}/{repo}/pull/{number}.png) ---

func (s *Server) handleOGPullRequest(w http.ResponseWriter, r *http.Request, owner, repoName, file string) {
	if s.cfg.PrivateAlpha {
		http.NotFound(w, r)
		return
	}
	owner = strings.TrimSpace(owner)
	repoName = strings.TrimSpace(repoName)
	file = strings.TrimSpace(file)
	if owner == "" || repoName == "" || !strings.HasSuffix(file, ".png") {
		http.NotFound(w, r)
		return
	}
	num, err := strconv.Atoi(strings.TrimSuffix(file, ".png"))
	if err != nil || num <= 0 {
		http.NotFound(w, r)
		return
	}
	rp, err := s.db.GetRepoByOwnerName(r.Context(), owner, repoName)
	if err != nil || rp.Visibility != "public" {
		http.NotFound(w, r)
		return
	}
	pr, err := s.db.GetPullRequestByNumber(r.Context(), rp.ID, num)
	if err != nil {
		http.NotFound(w, r)
		return
	}

	stateUpper := strings.ToUpper(strings.TrimSpace(pr.State))
	kicker := fmt.Sprintf("PR #%d · %s", pr.Number, stateUpper)
	kickerBG, kickerFG := ogSky, ogNavy
	switch stateUpper {
	case "MERGED":
		kickerBG, kickerFG = ogLavender, ogNavy
	case "CLOSED":
		kickerBG, kickerFG = ogCreamDark, ogNavy
	}

	desc := fmt.Sprintf("%s → %s", truncateUTF8(pr.HeadBranch, 44), truncateUTF8(pr.BaseBranch, 44))
	var pills []ogPill
	if pr.AuthorHandle != "" {
		pills = append(pills, ogPill{Text: "@" + truncateUTF8(pr.AuthorHandle, 32), BG: ogYellow, FG: ogNavy})
	}

	// Cheaply inspect manifest changed files & CI statuses for the PR tip (zero blob reads).
	headSnap := pr.HeadSnapshot
	baseSnap := pr.BaseSnapshot
	var previewTitle, previewMore string
	var previewRows []ogPreviewRow
	if st, serr := s.repoStoreFor(r.Context(), rp); serr == nil {
		meta, merr := s.getRepoMeta(r.Context(), st, rp)
		encrypted := false
		if merr == nil {
			encrypted = meta.Encrypted
		} else {
			encrypted = isRepoEncrypted(r.Context(), st)
		}
		if !encrypted {
			if pr.State == "open" {
				if merr == nil {
					if br, ok := meta.Branches[pr.HeadBranch]; ok && br.Snapshot != "" {
						headSnap = br.Snapshot
					}
					if br, ok := meta.Branches[pr.BaseBranch]; ok && br.Snapshot != "" {
						baseSnap = br.Snapshot
					}
				} else {
					if rf, _, rerr := manifest.ReadRef(r.Context(), st, pr.HeadBranch); rerr == nil && rf.Snapshot != "" {
						headSnap = rf.Snapshot
					}
					if rf, _, rerr := manifest.ReadRef(r.Context(), st, pr.BaseBranch); rerr == nil && rf.Snapshot != "" {
						baseSnap = rf.Snapshot
					}
				}
			}
			if baseSnap != "" && headSnap != "" {
				fromSnap := baseSnap
				if lca, lerr := manifest.FindLCA(r.Context(), st, baseSnap, headSnap); lerr == nil && lca != "" {
					fromSnap = lca
				}
				if fsObj, err1 := manifest.ReadSnapshot(r.Context(), st, fromSnap); err1 == nil {
					if hsObj, err2 := manifest.ReadSnapshot(r.Context(), st, headSnap); err2 == nil {
						if fm, err3 := manifest.Load(r.Context(), st, fsObj.Manifest); err3 == nil {
							if hm, err4 := manifest.Load(r.Context(), st, hsObj.Manifest); err4 == nil {
								if changes, derr := manifest.DiffManifests(r.Context(), st, fm, hm, fsObj.Manifest, hsObj.Manifest); derr == nil {
									label := fmt.Sprintf("%d files", len(changes))
									if len(changes) == 1 {
										label = "1 file"
									}
									pills = append(pills, ogPill{Text: label, BG: ogSky, FG: ogNavy})

									var addedCnt, modCnt, delCnt int
									for i, ch := range changes {
										switch ch.Kind {
										case manifest.ChangeAdded:
											addedCnt++
										case manifest.ChangeDeleted:
											delCnt++
										default:
											modCnt++
										}
										if i < 6 {
											b, bg, fg := ogChangeBadge(string(ch.Kind))
											previewRows = append(previewRows, ogPreviewRow{
												Badge:   b,
												BadgeBG: bg,
												BadgeFG: fg,
												Path:    ch.Path,
												Meta:    ogFileFormatTag(ch.Path),
											})
										}
									}
									if len(changes) > 0 {
										previewTitle = fmt.Sprintf("CHANGED FILES (%d)", len(changes))
										if len(changes) > len(previewRows) {
											previewMore = fmt.Sprintf("+ %d more files", len(changes)-len(previewRows))
										} else {
											var parts []string
											if addedCnt > 0 {
												parts = append(parts, fmt.Sprintf("+%d added", addedCnt))
											}
											if modCnt > 0 {
												parts = append(parts, fmt.Sprintf("~%d modified", modCnt))
											}
											if delCnt > 0 {
												parts = append(parts, fmt.Sprintf("-%d deleted", delCnt))
											}
											previewMore = strings.Join(parts, " · ")
										}
									}
								}
							}
						}
					}
				}
			}
		}
	}

	var secBadge string
	var secBG, secFG color.RGBA
	if headSnap != "" {
		if statuses, serr := s.db.ListCommitStatuses(r.Context(), rp.ID, headSnap); serr == nil && len(statuses) > 0 {
			switch summarizeCommitStatuses(statuses) {
			case "success":
				secBadge, secBG, secFG = "CI PASS", ogTeal, ogNavy
			case "failure":
				secBadge, secBG, secFG = "CI FAIL", ogCoral, ogWhite
			case "pending":
				secBadge, secBG, secFG = "CI PENDING", ogYellow, ogNavy
			}
		}
	}

	data, err := renderOGPNG(ogCardSpec{
		Kicker:         kicker,
		KickerBG:       kickerBG,
		KickerFG:       kickerFG,
		SecondaryBadge: secBadge,
		SecondaryBG:    secBG,
		SecondaryFG:    secFG,
		Eyebrow:        rp.OwnerHandle + "/" + rp.Name,
		Title:          truncateUTF8(pr.Title, 140),
		Description:    desc,
		DescMono:       true,
		Pills:          pills,
		PreviewTitle:   previewTitle,
		PreviewRows:    previewRows,
		PreviewMore:    previewMore,
		Footer:         fmt.Sprintf("%s/%s/%s/pull/%d", displayShareHost(s.baseURL(r)), rp.OwnerHandle, rp.Name, pr.Number),
	})
	if err != nil {
		http.Error(w, "could not render og card", http.StatusInternalServerError)
		return
	}
	writeOGPNG(w, data)
}

func summarizeCommitStatuses(statuses []db.CommitStatus) string {
	if len(statuses) == 0 {
		return "unknown"
	}
	hasPending := false
	for _, st := range statuses {
		switch st.State {
		case "failure", "error":
			return "failure"
		case "pending":
			hasPending = true
		}
	}
	if hasPending {
		return "pending"
	}
	return "success"
}

// --- Standard oEmbed 1.0 JSON Discovery Endpoint (GET /oembed?url=...) ---

type oembedResponse struct {
	Type            string `json:"type"`
	Version         string `json:"version"`
	Title           string `json:"title"`
	AuthorName      string `json:"author_name,omitempty"`
	AuthorURL       string `json:"author_url,omitempty"`
	ProviderName    string `json:"provider_name"`
	ProviderURL     string `json:"provider_url"`
	CacheAge        int    `json:"cache_age"`
	ThumbnailURL    string `json:"thumbnail_url"`
	ThumbnailWidth  int    `json:"thumbnail_width"`
	ThumbnailHeight int    `json:"thumbnail_height"`
	URL             string `json:"url"`
}

func (s *Server) oembedDiscoveryURL(base, pageURL string) string {
	return base + "/oembed?format=json&url=" + url.QueryEscape(pageURL)
}

func (s *Server) handleOEmbed(w http.ResponseWriter, r *http.Request) {
	format := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("format")))
	if format != "" && format != "json" {
		http.Error(w, "only json format is supported", http.StatusNotImplemented)
		return
	}
	rawTarget := strings.TrimSpace(r.URL.Query().Get("url"))
	if rawTarget == "" {
		http.Error(w, "url parameter is required", http.StatusBadRequest)
		return
	}
	u, err := url.Parse(rawTarget)
	if err != nil {
		http.Error(w, "invalid url", http.StatusBadRequest)
		return
	}
	base := s.baseURL(r)
	baseParsed, _ := url.Parse(base)
	// Strictly allow relative paths or http(s) URLs targeting this Hub instance.
	if u.Scheme != "" && u.Scheme != "http" && u.Scheme != "https" {
		http.Error(w, "unsupported url scheme", http.StatusBadRequest)
		return
	}
	if u.Scheme != "" && u.Host == "" {
		http.Error(w, "invalid url", http.StatusBadRequest)
		return
	}
	if u.Host != "" {
		if u.Scheme != "http" && u.Scheme != "https" {
			http.Error(w, "unsupported url scheme", http.StatusBadRequest)
			return
		}
		if baseParsed != nil && !strings.EqualFold(u.Host, baseParsed.Host) && !strings.EqualFold(u.Host, r.Host) {
			http.NotFound(w, r)
			return
		}
	}

	p := strings.Trim(u.Path, "/")
	if p == "" {
		http.NotFound(w, r)
		return
	}
	parts := strings.Split(p, "/")

	// 1. Shared diff: /d/{shortID}
	if len(parts) == 2 && parts[0] == "d" {
		shortID := parts[1]
		sd, ok := s.getSharedDiffMeta(r.Context(), shortID)
		if !ok {
			http.NotFound(w, r)
			return
		}
		report, ok := s.loadSharedDiffReport(r.Context(), sd)
		if !ok {
			http.NotFound(w, r)
			return
		}
		pageURL := base + "/d/" + url.PathEscape(shortID)
		w.Header().Set("Cache-Control", "public, max-age=300")
		writeJSON(w, http.StatusOK, oembedResponse{
			Type:            "link",
			Version:         "1.0",
			Title:           sanitizeShareTitle(sd.Title, report),
			ProviderName:    "furl hub",
			ProviderURL:     base,
			CacheAge:        300,
			ThumbnailURL:    base + "/og/d/" + url.PathEscape(shortID) + ".png",
			ThumbnailWidth:  ogWidth,
			ThumbnailHeight: ogHeight,
			URL:             pageURL,
		})
		return
	}

	// All repo & PR embeds require public visibility and PrivateAlpha == false.
	if s.cfg.PrivateAlpha || len(parts) < 2 {
		http.NotFound(w, r)
		return
	}
	owner, repoName := parts[0], parts[1]
	rp, err := s.db.GetRepoByOwnerName(r.Context(), owner, repoName)
	if err != nil || rp.Visibility != "public" {
		http.NotFound(w, r)
		return
	}

	// 2. Public Pull Request: /{owner}/{repo}/pull/{number} (or /commits/{snap})
	if len(parts) >= 4 && parts[2] == "pull" {
		num, nerr := strconv.Atoi(parts[3])
		if nerr != nil || num <= 0 {
			http.NotFound(w, r)
			return
		}
		pr, perr := s.db.GetPullRequestByNumber(r.Context(), rp.ID, num)
		if perr != nil {
			http.NotFound(w, r)
			return
		}
		prURL := fmt.Sprintf("%s/%s/%s/pull/%d", base, url.PathEscape(rp.OwnerHandle), url.PathEscape(rp.Name), pr.Number)
		authorName := ""
		authorURL := ""
		if pr.AuthorHandle != "" {
			authorName = "@" + pr.AuthorHandle
			authorURL = base + "/" + url.PathEscape(pr.AuthorHandle)
		}
		w.Header().Set("Cache-Control", "public, max-age=300")
		writeJSON(w, http.StatusOK, oembedResponse{
			Type:            "link",
			Version:         "1.0",
			Title:           fmt.Sprintf("#%d %s · %s/%s", pr.Number, pr.Title, rp.OwnerHandle, rp.Name),
			AuthorName:      authorName,
			AuthorURL:       authorURL,
			ProviderName:    "furl hub",
			ProviderURL:     base,
			CacheAge:        300,
			ThumbnailURL:    fmt.Sprintf("%s/og/r/%s/%s/pull/%d.png", base, url.PathEscape(rp.OwnerHandle), url.PathEscape(rp.Name), pr.Number),
			ThumbnailWidth:  ogWidth,
			ThumbnailHeight: ogHeight,
			URL:             prURL,
		})
		return
	}

	// 3. Public Repo Home / Tree: /{owner}/{repo} or /{owner}/{repo}/tree/...
	if len(parts) == 2 || (len(parts) >= 3 && parts[2] == "tree") {
		repoURL := fmt.Sprintf("%s/%s/%s", base, url.PathEscape(rp.OwnerHandle), url.PathEscape(rp.Name))
		title := rp.OwnerHandle + "/" + rp.Name
		if d := strings.TrimSpace(rp.Description); d != "" {
			title += " — " + truncateUTF8(d, 100)
		}
		w.Header().Set("Cache-Control", "public, max-age=300")
		writeJSON(w, http.StatusOK, oembedResponse{
			Type:            "link",
			Version:         "1.0",
			Title:           title,
			AuthorName:      "@" + rp.OwnerHandle,
			AuthorURL:       base + "/" + url.PathEscape(rp.OwnerHandle),
			ProviderName:    "furl hub",
			ProviderURL:     base,
			CacheAge:        300,
			ThumbnailURL:    fmt.Sprintf("%s/og/r/%s/%s.png", base, url.PathEscape(rp.OwnerHandle), url.PathEscape(rp.Name)),
			ThumbnailWidth:  ogWidth,
			ThumbnailHeight: ogHeight,
			URL:             repoURL,
		})
		return
	}

	http.NotFound(w, r)
}

// --- Branded Pure-Go SVG Status Badges (GET /badge/{owner}/{repo}.svg) ---

func (s *Server) serveBadgePath(w http.ResponseWriter, r *http.Request) {
	if s.cfg.PrivateAlpha {
		http.NotFound(w, r)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/badge/")
	parts := strings.Split(rest, "/")
	if len(parts) != 2 || !strings.HasSuffix(parts[1], ".svg") {
		http.NotFound(w, r)
		return
	}
	owner := strings.TrimSpace(parts[0])
	repoName := strings.TrimSpace(strings.TrimSuffix(parts[1], ".svg"))
	if owner == "" || repoName == "" {
		http.NotFound(w, r)
		return
	}
	rp, err := s.db.GetRepoByOwnerName(r.Context(), owner, repoName)
	if err != nil || rp.Visibility != "public" {
		http.NotFound(w, r)
		return
	}

	kind := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("kind")))
	label, value, bg, fg := s.badgeContent(r.Context(), rp, kind)
	svg := renderBadgeSVG(label, value, bg, fg)

	w.Header().Set("Content-Type", "image/svg+xml; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; sandbox")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "public, max-age=120")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(svg))
}

func (s *Server) badgeContent(ctx context.Context, rp *db.Repo, kind string) (label, value, bg, fg string) {
	switch kind {
	case "ci", "status":
		label = "ci"
		value = "unknown"
		bg = "#F4ECDC"
		fg = "#14213D"
		if st, err := s.repoStoreFor(ctx, rp); err == nil {
			branch := strings.TrimSpace(rp.DefaultBranch)
			if branch == "" {
				branch = "main"
			}
			if rf, _, rerr := manifest.ReadRef(ctx, st, branch); rerr == nil && rf.Snapshot != "" {
				if statuses, serr := s.db.ListCommitStatuses(ctx, rp.ID, rf.Snapshot); serr == nil && len(statuses) > 0 {
					switch summarizeCommitStatuses(statuses) {
					case "success":
						value, bg, fg = "passing", "#2EC4B6", "#14213D"
					case "failure":
						value, bg, fg = "failing", "#FF6B4A", "#FFFFFF"
					case "pending":
						value, bg, fg = "pending", "#FFD166", "#14213D"
					}
				}
			}
		}
		return label, value, bg, fg
	case "stars":
		return "furl stars", strconv.Itoa(rp.StarCount), "#FFD166", "#14213D"
	case "prs":
		openCnt, _, _, _ := s.db.CountPullRequestsByState(ctx, rp.ID)
		return "open PRs", strconv.Itoa(openCnt), "#BAE6FD", "#14213D"
	default:
		return "furl", truncateUTF8(rp.OwnerHandle+"/"+rp.Name, 48), "#2EC4B6", "#14213D"
	}
}

// renderBadgeSVG builds a crisp neo-brutalist SVG pill badge with strict XML
// escaping and zero external fonts/scripts.
func renderBadgeSVG(label, value, rightBG, rightFG string) string {
	leftW := max(46, len([]rune(label))*7+16)
	rightW := max(54, len([]rune(value))*7+16)
	totalW := leftW + rightW
	escLabel := html.EscapeString(label)
	escValue := html.EscapeString(value)
	title := html.EscapeString(label + ": " + value)
	return fmt.Sprintf(
		`<svg xmlns="http://www.w3.org/2000/svg" width="%d" height="22" role="img" aria-label="%s">`+
			`<title>%s</title>`+
			`<clipPath id="r"><rect x="1" y="1" width="%d" height="20" rx="5" fill="#fff"/></clipPath>`+
			`<g clip-path="url(#r)">`+
			`<rect x="1" y="1" width="%d" height="20" fill="#14213D"/>`+
			`<rect x="%d" y="1" width="%d" height="20" fill="%s"/>`+
			`</g>`+
			`<rect x="1" y="1" width="%d" height="20" rx="5" fill="none" stroke="#14213D" stroke-width="1.5"/>`+
			`<g font-family="ui-monospace,SFMono-Regular,Menlo,monospace" font-size="11" font-weight="700" text-anchor="middle">`+
			`<text x="%d" y="15" fill="#FBF7EF">%s</text>`+
			`<text x="%d" y="15" fill="%s">%s</text>`+
			`</g>`+
			`</svg>`,
		totalW+2, title, title,
		totalW,
		leftW,
		leftW+1, rightW, rightBG,
		totalW,
		1+leftW/2, escLabel,
		1+leftW+rightW/2, rightFG, escValue,
	)
}
