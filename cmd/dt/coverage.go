package main

import (
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/cubbit/dittofs/test/harness/coverage"
)

// newCoverage is the coverage command: merge a run's per-command profiles
// into one, or summarise a profile by codecov.yml's component cards.
func newCoverage() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "coverage",
		Short: "Merge Go coverage profiles and summarise them by their component cards",
	}
	cmd.AddCommand(newCoverageMerge(), newCoverageSummary())
	return cmd
}

func newCoverageMerge() *cobra.Command {
	var output string
	cmd := &cobra.Command{
		Use:   "merge FILES...",
		Short: "Union coverage profiles, which must share a mode, into one profile",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if output == "" {
				return fmt.Errorf("merge needs -o FILE")
			}
			var merged coverage.Profile
			for _, name := range args {
				f, err := os.Open(name)
				if err != nil {
					return err
				}
				p, err := coverage.Read(f)
				_ = f.Close()
				if err != nil {
					return fmt.Errorf("%s: %w", name, err)
				}
				if merged, err = merged.Add(p); err != nil {
					return err
				}
			}
			if merged.Mode == "" {
				return fmt.Errorf("merge needs at least one profile")
			}
			out, err := os.Create(output)
			if err != nil {
				return err
			}
			if err := merged.Write(out); err != nil {
				_ = out.Close()
				return err
			}
			return out.Close()
		},
	}
	cmd.Flags().StringVarP(&output, "output", "o", "", "where to write the merged profile")
	return cmd
}

func newCoverageSummary() *cobra.Command {
	var config, format string
	cmd := &cobra.Command{
		Use:   "summary FILE",
		Short: "Print the total and each component card's statement coverage, as Markdown or Slack text",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			f, err := os.Open(args[0])
			if err != nil {
				return err
			}
			p, err := coverage.Read(f)
			_ = f.Close()
			if err != nil {
				return fmt.Errorf("%s: %w", args[0], err)
			}
			cfgFile, err := os.Open(config)
			if err != nil {
				return err
			}
			cfg, err := coverage.ParseConfig(cfgFile)
			_ = cfgFile.Close()
			if err != nil {
				return fmt.Errorf("%s: %w", config, err)
			}
			covered, total := p.StatementsIgnoring(cfg.Ignore)
			out := cmd.OutOrStdout()
			switch format {
			case "md":
				esc := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
				fmt.Fprintf(out, "**dt statement coverage** (%s mode): %.2f%% (%d/%d); Codecov counts lines, so its cards differ\n\n", p.Mode, percent(covered, total), covered, total)
				fmt.Fprintln(out, "| Component | Coverage | Statements |")
				fmt.Fprintln(out, "| --- | ---: | ---: |")
				for _, s := range p.Summarize(cfg) {
					if s.Total == 0 {
						fmt.Fprintf(out, "| %s | — | 0/0 |\n", esc.Replace(s.Name))
						continue
					}
					fmt.Fprintf(out, "| %s | %.2f%% | %d/%d |\n", esc.Replace(s.Name), percent(s.Covered, s.Total), s.Covered, s.Total)
				}
			case "slack":
				fmt.Fprintf(out, "*dt statement coverage* (%s mode): %.2f%% (%d/%d); Codecov counts lines, so its cards differ\n", p.Mode, percent(covered, total), covered, total)
				esc := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
				for _, s := range p.Summarize(cfg) {
					if s.Total == 0 {
						continue
					}
					fmt.Fprintf(out, "%s: %.2f%%\n", esc.Replace(s.Name), percent(s.Covered, s.Total))
				}
			default:
				return fmt.Errorf("--format %q is not md or slack", format)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&config, "config", "codecov.yml", "the codecov.yml whose component cards name the summary's rows")
	cmd.Flags().StringVar(&format, "format", "md", "md for the job summary, slack for the channel's text")
	return cmd
}

func percent(covered, total int) float64 {
	if total == 0 {
		return 0
	}
	return 100 * float64(covered) / float64(total)
}
