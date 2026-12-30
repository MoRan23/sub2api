export function readOpenAIHTTPOptions(extra?: Record<string, unknown> | null) {
  return {
    openai_output_token_replay: extra?.openai_output_token_replay === true,
    openai_concurrent_reasoning_summaries: extra?.openai_concurrent_reasoning_summaries !== false,
    openai_reasoning_effort_updates: extra?.openai_reasoning_effort_updates !== false
  }
}

export type OpenAIHTTPOptions = ReturnType<typeof readOpenAIHTTPOptions>
