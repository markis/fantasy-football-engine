package mcp

import (
	"context"
	"errors"
)

var errPipelineTriggerNotEnabled = errors.New("pipeline trigger not enabled")

// registerPipelineTools registers the pipeline control tool.
func (s *Server) registerPipelineTools() {
	s.registerTool(Tool{
		Name: "trigger_pipeline",
		Description: "Manually trigger a named pipeline or sync step " +
			"(e.g. pipeline.fetch, pipeline.enrich_embed_dedup_cluster, pipeline.stories, sync.players, " +
			"sync.fantasycalc, sync.leaguemates). Requires pipeline trigger to be enabled.",
		InputSchema: map[string]any{
			schemaType: schemaTypeObject,
			schemaProperties: map[string]any{
				paramStep: map[string]any{schemaType: schemaTypeString, schemaDescription: "Pipeline step name"},
			},
			schemaRequired: []string{paramStep},
		},
		Annotations: map[string]any{
			"readOnlyHint": false,
		},
		Handler: func(ctx context.Context, args map[string]any) (any, error) {
			if s.trigger == nil {
				return nil, errPipelineTriggerNotEnabled
			}
			step := getStr(args, paramStep)
			if err := s.trigger(ctx, step); err != nil {
				return nil, err
			}
			return map[string]any{toolStatus: statusOK, paramStep: step}, nil
		},
	})
}
