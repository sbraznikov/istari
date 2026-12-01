package vcs

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
)

// Commit is a commit of a pull request: its SHA and the first line of its
// message.
type Commit struct {
	SHA     string
	Subject string
}

// Changes is what a pull request changes, as auto mode weighs it (spec
// section 4.8).
type Changes struct {
	// Head is the pull request's head commit the changes are of.
	Head string
	// Paths are the changed files; a renamed file names its old path too.
	Paths []string
	// Files are the changed files counted once, a rename as one.
	Files int
	// Lines are the changed lines: additions plus deletions.
	Lines int
	// MergeDanger is the text of the description's Merge Danger section, ""
	// without one.
	MergeDanger string
}

// Changes reads the pull request's changed files, over every page, and its
// description's Merge Danger section.
func (c *Client) Changes(ctx context.Context, repo string, n int) (Changes, error) {
	var pr struct {
		Body string `json:"body"`
		Head struct {
			SHA string `json:"sha"`
		} `json:"head"`
	}
	if err := c.do(ctx, repo, http.MethodGet, fmt.Sprintf("/repos/%s/pulls/%d", repo, n), nil, &pr); err != nil {
		return Changes{}, err
	}
	out := Changes{Head: pr.Head.SHA, MergeDanger: section(pr.Body, "Merge Danger")}
	err := c.pages(ctx, repo, fmt.Sprintf("/repos/%s/pulls/%d/files", repo, n), func(data []byte) error {
		var files []struct {
			Filename         string `json:"filename"`
			PreviousFilename string `json:"previous_filename"`
			Additions        int    `json:"additions"`
			Deletions        int    `json:"deletions"`
		}
		if err := json.Unmarshal(data, &files); err != nil {
			return fmt.Errorf("github: files of pull request %d: %w", n, err)
		}
		for _, f := range files {
			out.Paths = append(out.Paths, f.Filename)
			if f.PreviousFilename != "" {
				out.Paths = append(out.Paths, f.PreviousFilename)
			}
			out.Files++
			out.Lines += f.Additions + f.Deletions
		}
		return nil
	})
	if err != nil {
		return Changes{}, err
	}
	return out, nil
}

// Commits reads the pull request's commits, over every page, oldest first:
// each one's SHA and the first line of its message.
func (c *Client) Commits(ctx context.Context, repo string, n int) ([]Commit, error) {
	var out []Commit
	err := c.pages(ctx, repo, fmt.Sprintf("/repos/%s/pulls/%d/commits", repo, n), func(data []byte) error {
		var commits []struct {
			SHA    string `json:"sha"`
			Commit struct {
				Message string `json:"message"`
			} `json:"commit"`
		}
		if err := json.Unmarshal(data, &commits); err != nil {
			return fmt.Errorf("github: commits of pull request %d: %w", n, err)
		}
		for _, cm := range commits {
			subject, _, _ := strings.Cut(cm.Commit.Message, "\n")
			out = append(out, Commit{SHA: cm.SHA, Subject: subject})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// pages reads every page of a list at path and gives each page's body to
// read.
func (c *Client) pages(ctx context.Context, repo, path string, read func(data []byte) error) error {
	next := c.base + path + "?per_page=100"
	for next != "" {
		data, header, err := c.sendAs(ctx, repo, http.MethodGet, next, "application/vnd.github+json", nil)
		if err != nil {
			return err
		}
		if err := read(data); err != nil {
			return err
		}
		next = ""
		if m := nextLink.FindStringSubmatch(header.Get("Link")); m != nil {
			next = m[1]
		}
	}
	return nil
}

var nextLink = regexp.MustCompile(`<([^>]+)>;\s*rel="next"`)

// section returns the text under the Markdown heading named title, up to the
// next heading; "" when there is no such heading.
func section(body, title string) string {
	var b strings.Builder
	in := false
	for line := range strings.Lines(body) {
		if heading, ok := strings.CutPrefix(strings.TrimSpace(line), "#"); ok {
			if in {
				break
			}
			in = strings.EqualFold(strings.TrimSpace(strings.TrimLeft(heading, "#")), title)
			continue
		}
		if in {
			b.WriteString(line)
		}
	}
	return strings.TrimSpace(b.String())
}
