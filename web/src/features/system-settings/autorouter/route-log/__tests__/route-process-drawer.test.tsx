/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, expect, test, vi } from 'vitest'

import { api } from '@/lib/api'

import { RouteProcessDrawer } from '../route-process-drawer'
import type {
  RouteLog,
  RouteResult,
  RouteTrace,
  RouteTraceMode,
} from '../types'

const { navigate } = vi.hoisted(() => ({ navigate: vi.fn() }))
vi.mock('@tanstack/react-router', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@tanstack/react-router')>()),
  useNavigate: () => navigate,
}))

afterEach(() => {
  navigate.mockReset()
})

const logItem = {
  id: 1,
  created_at: 1_760_000_000,
  request_id: 'req-1',
  request_params: '',
  user_id: 42,
  token_id: 7,
  using_group: 'vip',
  outcome: 'routed' as const,
  judgment: 'live',
  source: 'jev',
  task_type: 'code.build',
  model: 'sonnet',
  effort: 'high',
  preference: 'balanced',
  jev_latency_ms: 120,
}

const routedTrace: RouteTrace = {
  request: { protocol: 'anthropic', human_turns: 2, text_runes: 80 },
  judgment: 'live',
  validity: { profiles: ['code.build', 'code'] },
  effort: { difficulty: 3, base: 'high', threshold: 0.5, benefit: 0.2 },
  ladder: [
    {
      profile: 'code.build',
      models: 3,
      outcome: 'compared',
      model: 'sonnet',
      skipped: [{ model: 'opus', score: 0.97, reason: 'capability' }],
      skipped_more: 3,
    },
  ],
}

const rawDimensions = {
  quality: 0.93,
  cost: 0.07,
  capacity: 0.12,
  success: 0.18,
  temperature: 0.12,
}

const dimensions = {
  ...rawDimensions,
  quality: 0.93 / 1.3,
  cost: 0.07 / 1.3,
  capacity: 0.12 / 1.3,
  success: 0.18 / 1.3,
}

function candidate(
  model: string,
  score: number,
  price: number,
  probability: number
) {
  return {
    model,
    score,
    price,
    cost_score: model === 'sonnet' ? 0.4 : 1,
    capacity: model === 'sonnet' ? 0.5 : 0.5,
    success: model === 'sonnet' ? 0.98 : 0.96,
    samples: 20,
    utility: score,
    probability,
  }
}

const routed: RouteLog = {
  ...logItem,
  outcome: 'routed',
  detail: {
    result: {
      resolved_model: 'sonnet',
      model: 'sonnet',
      profile: 'code.build',
      source: 'jev',
      preference: 'balanced',
      effort: 'high',
      effort_in_body: true,
      effort_action: 'set',
      applied_effort: 'high',
      decision: {
        task_type: 'code.build',
        task_type_probability: 0.91,
        difficulty: 3,
        task_change: 0.1,
        larger_model_benefit: 0.2,
      },
      pick: {
        chosen: 'sonnet',
        dimensions,
        band: [
          candidate('sonnet', 0.95, 4, 0.55),
          candidate('haiku', 0.93, 1, 0.45),
        ],
      },
      jev: { endpoint: 'https://jev.example', latency_ms: 120 },
    },
    trace: routedTrace,
  },
}

function renderDrawer(props: {
  requestId?: string
  summary?: RouteResult
  scope?: 'all' | 'self'
  onClose?: () => void
}) {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
  render(
    <QueryClientProvider client={client}>
      <RouteProcessDrawer
        requestId={props.requestId ?? 'req-1'}
        summary={props.summary}
        scope={props.scope}
        onClose={props.onClose ?? (() => undefined)}
      />
    </QueryClientProvider>
  )
}

function mockLog(data: RouteLog | null) {
  return vi
    .spyOn(api, 'get')
    .mockResolvedValue({ data: { success: true, data } })
}

test('a recorded log shows its steps in order, from the request to the result', async () => {
  mockLog(routed)
  renderDrawer({})

  await screen.findByText('Request')
  const titles = [
    'Request',
    'Classification',
    'Validity check',
    'Model selection',
    'Reasoning effort',
    'Result',
  ]
  titles.slice(1).forEach((title, index) => {
    const previous = screen.getByText(titles[index])
    expect(
      previous.compareDocumentPosition(screen.getByText(title)) &
        Node.DOCUMENT_POSITION_FOLLOWING,
      `${title} comes after ${titles[index]}`
    ).toBeTruthy()
  })
  expect(api.get).toHaveBeenCalledWith('/api/auto-route-logs/req-1')
})

test('classification shows the Langfuse observation link from the recorded detail', async () => {
  mockLog({
    ...routed,
    detail: {
      ...routed.detail,
      langfuse_trace_url:
        'https://langfuse.example/project/p/traces/t?observation=o',
    },
  })
  renderDrawer({})

  const link = await screen.findByRole('link', { name: 'Open Langfuse Trace' })
  expect(link).toHaveAttribute(
    'href',
    'https://langfuse.example/project/p/traces/t?observation=o'
  )
  expect(link).toHaveAttribute('target', '_blank')
  expect(link).toHaveAttribute('rel', 'noreferrer')
})

test('self scope reads the process from the /self endpoint', async () => {
  mockLog(routed)
  renderDrawer({ scope: 'self' })

  await screen.findByText('Request')
  expect(api.get).toHaveBeenCalledWith('/api/auto-route-logs/self/req-1')
})

test('a trace that lost its request facts skips that step instead of crashing the drawer', async () => {
  // 模拟被改库改坏的 detail：线上到达的是未校验的 JSON，类型上必填的字段可能缺失。
  mockLog({
    ...logItem,
    detail: JSON.parse(
      '{"result":{"resolved_model":"model-a"},"trace":{"judgment":"live"}}'
    ),
  })
  renderDrawer({})

  expect(await screen.findByText('Classification')).toBeVisible()
  expect(await screen.findByText('Result')).toBeVisible()
  expect(screen.queryByText('Request')).not.toBeInTheDocument()
})

test('the model that was chosen is marked in the comparison, and a better-ranked model says why it was skipped', async () => {
  mockLog(routed)
  renderDrawer({})

  const chosenRow = (await screen.findByText('Chosen')).closest('tr')
  expect(chosenRow).not.toBeNull()
  expect(within(chosenRow as HTMLElement).getByText('sonnet')).toBeVisible()
  expect(screen.queryAllByText('Chosen')).toHaveLength(1)
  expect(
    screen.getByText('Capabilities fall short of the request', { exact: false })
  ).toBeVisible()
  expect(screen.getByText('opus')).toBeVisible()
  expect(screen.getByText('and 3 more')).toBeVisible()
})

test('a comparison by platform cost shows the multiplier of each candidate, where it came from and the compared cost', async () => {
  mockLog({
    ...routed,
    detail: {
      ...routed.detail,
      result: {
        ...routed.detail?.result,
        pick: {
          chosen: 'sonnet',
          dimensions,
          band: [
            {
              ...candidate('sonnet', 0.95, 4, 0.55),
              cost_multiplier: 0.25,
              cost: 1,
              channel_id: 12,
              channels: 1,
              cost_source: 'scheduler',
            },
            {
              ...candidate('haiku', 0.93, 1.5, 0.45),
              cost_multiplier: 0.8,
              cost: 1.2,
              channels: 2,
              cost_source: 'expected',
              preview: 'not_cached',
            },
          ],
          preview: { status: 'answered' },
        },
      },
    },
  })
  renderDrawer({})

  expect(
    await screen.findByRole('columnheader', { name: 'Cost multiplier' })
  ).toBeVisible()
  expect(
    screen.getByRole('columnheader', { name: 'Compared cost' })
  ).toBeVisible()
  const chosenRow = screen.getByText('Chosen').closest('tr') as HTMLElement
  expect(within(chosenRow).getByText('× 0.2500')).toBeVisible()
  expect(screen.getByRole('columnheader', { name: 'Cost score' })).toBeVisible()
  expect(screen.getByRole('columnheader', { name: 'Capacity' })).toBeVisible()
  expect(screen.getByRole('columnheader', { name: 'Success' })).toBeVisible()
  const probability = screen.getByRole('columnheader', { name: 'Probability' })
  expect(probability).toBeVisible()
  expect(probability.previousElementSibling).toHaveTextContent('Utility')
  expect(within(chosenRow).getByText('0.4000')).toBeVisible()
  expect(within(chosenRow).getByText('0.5000')).toBeVisible()
  expect(within(chosenRow).getByText('0.9800')).toBeVisible()
  expect(within(chosenRow).getByText('0.5500')).toBeVisible()
  expect(
    within(chosenRow).getByText('Scheduler picks channel #12')
  ).toBeVisible()
  const otherRow = screen.getByText('haiku').closest('tr') as HTMLElement
  expect(within(otherRow).getByText('Expected over 2 channels')).toBeVisible()
  expect(
    within(otherRow).getByText('The scheduler has not loaded this model yet')
  ).toBeVisible()
  expect(
    screen.getByText(
      /The cost multiplier never changes what the user is billed/
    )
  ).toBeVisible()
  expect(
    screen.queryByText(/so every multiplier follows the native routing rules/)
  ).not.toBeInTheDocument()
})

test.each([
  [
    { status: 'unsupported' },
    'The scheduler address does not serve /v1/preview (HTTP 404: the scheduler is too old, or a gateway in front of it only passes /v1/schedule), so every multiplier follows the native routing rules.',
  ],
  [
    { status: 'failed', http_status: 503 },
    'The scheduler preview failed with HTTP 503, so every multiplier follows the native routing rules.',
  ],
])(
  'a comparison the scheduler preview did not answer says why (%o)',
  async (preview, caption) => {
    mockLog({
      ...routed,
      detail: {
        ...routed.detail,
        result: {
          ...routed.detail?.result,
          pick: {
            chosen: 'sonnet',
            dimensions,
            band: [
              {
                ...candidate('sonnet', 0.95, 4, 1),
                cost_multiplier: 0.25,
                cost: 1,
                channel_id: 12,
                channels: 1,
                cost_source: 'expected',
              },
            ],
            preview,
          },
        },
      },
    })
    renderDrawer({})

    expect(await screen.findByText(caption)).toBeVisible()
  }
)

test('a model the scheduler could not place says so in the skipped list', async () => {
  const baseTrace = routed.detail?.trace
  if (!baseTrace) throw new Error('the fixture has no trace')
  mockLog({
    ...routed,
    detail: {
      ...routed.detail,
      trace: {
        ...routedTrace,
        ladder: [
          {
            profile: 'code.build',
            models: 3,
            outcome: 'compared',
            model: 'sonnet',
            skipped: [
              { model: 'opus', score: 0.97, reason: 'scheduler_no_candidate' },
            ],
          },
        ],
      },
    },
  })
  renderDrawer({})

  expect(
    await screen.findByText(
      'The scheduler has no channel that can take it right now',
      { exact: false }
    )
  ).toBeVisible()
})

test('a comparison by user price alone keeps the original columns', async () => {
  mockLog(routed)
  renderDrawer({})

  await screen.findByText('Chosen')
  expect(
    screen.queryByRole('columnheader', { name: 'Cost multiplier' })
  ).not.toBeInTheDocument()
  expect(
    screen.queryByText(
      /The cost multiplier never changes what the user is billed/
    )
  ).not.toBeInTheDocument()
})

test('a request no model could serve shows the failure and the reasons by count', async () => {
  mockLog({
    ...logItem,
    outcome: 'failed',
    judgment: 'unroutable',
    model: '',
    detail: {
      error: 'auto router found no available model for this token and group',
      trace: {
        request: { human_turns: 1, text_runes: 5 },
        judgment: 'unroutable',
        unroutable: {
          reasons: [
            { reason: 'no_channel', count: 7, examples: ['gpt-6', 'opus'] },
            { reason: 'unpriced', count: 1, examples: ['mystery'] },
          ],
        },
      },
    },
  })
  renderDrawer({})

  expect(await screen.findByText('No model available')).toBeVisible()
  expect(
    screen.getByText(
      'auto router found no available model for this token and group'
    )
  ).toBeVisible()
  expect(screen.getByText('No enabled channel serves it')).toBeVisible()
  expect(screen.getByText('× 7')).toBeVisible()
  expect(screen.getByText('gpt-6')).toBeVisible()
})

test('without a recorded log the summary of the usage log is shown, with a notice', async () => {
  mockLog(null)
  renderDrawer({
    summary: {
      resolved_model: 'sonnet-high',
      model: 'sonnet',
      source: 'cache',
      pick: routed.detail?.result?.pick,
    },
  })

  expect(
    await screen.findByText(
      /No detailed routing log was recorded for this request/
    )
  ).toBeVisible()
  expect(screen.getByText('sonnet-high')).toBeVisible()
  expect(screen.queryByText('Classification')).not.toBeInTheDocument()
  // With no selection step to hold it, the comparison sits under the result.
  expect(screen.getAllByText('Chosen')).toHaveLength(1)
})

test('without a recorded log or a summary it says nothing was recorded', async () => {
  mockLog(null)
  renderDrawer({})

  expect(
    await screen.findByText('No routing log was recorded for this request')
  ).toBeVisible()
})

test('a failed request for the log offers a retry instead of an empty drawer', async () => {
  vi.spyOn(api, 'get').mockRejectedValue(new Error('network down'))
  renderDrawer({})

  expect(
    await screen.findByText('Failed to load the routing process')
  ).toBeVisible()
  expect(screen.getByText('network down')).toBeVisible()
})

test('a continued request names the previous model and says its effort was held', async () => {
  mockLog({
    ...logItem,
    detail: {
      result: {
        resolved_model: 'coder',
        model: 'coder',
        effort: 'high',
        source: 'inherit',
      },
      trace: {
        request: {
          human_turns: 3,
          text_runes: 20,
          previous_runes: 30,
          truncated: true,
        },
        judgment: 'cache',
        validity: { profiles: ['code.build'] },
        continuation: {
          previous: 'coder',
          task_change: 0.2,
          threshold: 0.5,
          continued: true,
        },
        effort: {
          difficulty: 1,
          base: 'low',
          threshold: 0.5,
          floored: true,
          benefit: 0.1,
        },
      },
    },
  })
  renderDrawer({})

  expect(await screen.findByText('Continued the previous task')).toBeVisible()
  expect(screen.getByText('Held at the previous effort')).toBeVisible()
  expect(screen.getByText('0.2000 against a threshold of 0.5000')).toBeVisible()
  expect(screen.getByText('30 characters')).toBeVisible()
  expect(screen.getByText('Truncated before classification')).toBeVisible()
  expect(screen.queryByText('Model selection')).not.toBeInTheDocument()
})

test.each([
  [0.9, 'A new task'],
  [0.1, 'The previous model can no longer serve'],
])(
  'a request that left the previous model after a task change of %s says "%s"',
  async (taskChange, verdict) => {
    mockLog({
      ...logItem,
      detail: {
        trace: {
          request: { human_turns: 2, text_runes: 20 },
          judgment: 'live',
          continuation: {
            previous: 'coder',
            task_change: taskChange,
            threshold: 0.5,
            continued: false,
          },
        },
      },
    })
    renderDrawer({})

    expect(await screen.findByText(verdict)).toBeVisible()
  }
)

test.each([
  [
    'set',
    'high',
    "Written into the request, replacing the client's own setting.",
  ],
  [
    'strip',
    '',
    "The model does not support reasoning, so the client's reasoning settings were removed.",
  ],
  ['keep', '', "The client's own reasoning settings were left untouched."],
] as const)(
  'effort written into the body with action %s says what became of the client’s settings',
  async (action, applied, note) => {
    mockLog({
      ...logItem,
      detail: {
        result: {
          model: 'reasoner',
          effort: 'high',
          effort_in_body: true,
          effort_action: action,
          applied_effort: applied,
        },
        trace: {
          request: { human_turns: 1, text_runes: 5 },
          judgment: 'live',
          effort: {
            difficulty: 2,
            base: 'medium',
            threshold: 0.5,
            benefit: 0.7,
            upgraded: true,
          },
        },
      },
    })
    renderDrawer({})

    expect(await screen.findByText(note)).toBeVisible()
    expect(
      screen.getByText('Raised one step by the larger-model benefit')
    ).toBeVisible()
    expect(
      screen.getByText('Effort sent').nextElementSibling
    ).toHaveTextContent(applied || 'None')
  }
)

test.each([
  ['sonnet-high', 'Sent as part of the model name.'],
  [
    'sonnet',
    'No model variant carries this effort, so the provider default applies.',
  ],
])(
  'a model without a reasoning declaration that ran as %s says how the effort reached it',
  async (resolved, note) => {
    mockLog({
      ...logItem,
      detail: {
        result: { model: 'sonnet', resolved_model: resolved, effort: 'high' },
        trace: {
          request: { human_turns: 1, text_runes: 5 },
          judgment: 'live',
          effort: { difficulty: 2, base: 'high', threshold: 0.5, benefit: 0.1 },
        },
      },
    })
    renderDrawer({})

    expect(await screen.findByText(note)).toBeVisible()
    expect(screen.queryByText('Effort sent')).not.toBeInTheDocument()
  }
)

test('a classifier failure says there was no decision and that the default models were used', async () => {
  mockLog({
    ...logItem,
    detail: {
      result: {
        resolved_model: 'general',
        model: 'general',
        jev: {
          endpoint: 'https://jev.example',
          latency_ms: 5000,
          error: 'jev failed: timeout',
        },
      },
      trace: {
        request: { human_turns: 1, text_runes: 9 },
        judgment: 'live_failed',
        validity: { error: 'no_decision' },
        ladder: [
          {
            profile: 'general',
            models: 2,
            outcome: 'first_available',
            model: 'general',
          },
        ],
      },
    },
  })
  renderDrawer({})

  expect(await screen.findByText('Classifier failed')).toBeVisible()
  expect(screen.getByText('jev failed: timeout')).toBeVisible()
  expect(screen.getByText('The classifier gave no answer')).toBeVisible()
  expect(screen.queryByText('Valid')).not.toBeInTheDocument()
  expect(screen.getByText('First servable model in list order')).toBeVisible()
})

test.each([
  ['no_difficulty', 'The answer carries no difficulty'],
  ['invalid_task_type', 'The task type is none of the options'],
])('an invalid answer with error %s says why', async (error, label) => {
  mockLog({
    ...logItem,
    detail: {
      trace: {
        request: { human_turns: 1, text_runes: 9 },
        judgment: 'live',
        validity: { error },
        ladder: [
          {
            profile: 'general',
            models: 2,
            outcome: 'first_available',
            model: 'general',
          },
        ],
      },
    },
  })
  renderDrawer({})

  expect(await screen.findByText(label)).toBeVisible()
  expect(screen.queryByText('Valid')).not.toBeInTheDocument()
})

test('an unknown task type is a valid answer with no ranking, and the previous route is kept', async () => {
  mockLog({
    ...logItem,
    task_type: 'unknown',
    source: 'inherit',
    detail: {
      result: {
        resolved_model: 'coder',
        model: 'coder',
        effort: 'high',
        source: 'inherit',
      },
      trace: {
        request: { human_turns: 2, text_runes: 2, previous_runes: 30 },
        judgment: 'live',
        validity: {},
        ladder: [
          { profile: 'code.build', outcome: 'inherited', model: 'coder' },
        ],
      },
    },
  })
  renderDrawer({})

  expect(await screen.findByText('Valid')).toBeVisible()
  expect(
    screen.queryByText('Rankings to try, most specific first')
  ).not.toBeInTheDocument()
  expect(screen.getByText('Kept the previous route')).toBeVisible()
})

test('an effort held at the previous one and then raised by the benefit lists the hold first', async () => {
  mockLog({
    ...logItem,
    task_type: 'unknown',
    effort: 'xhigh',
    detail: {
      result: {
        resolved_model: 'coder',
        model: 'coder',
        effort: 'xhigh',
        source: 'jev',
        effort_override: true,
      },
      trace: {
        request: { human_turns: 2, text_runes: 40, previous_runes: 30 },
        judgment: 'live',
        validity: {},
        effort: {
          difficulty: 1,
          base: 'low',
          threshold: 0.5,
          benefit: 0.7,
          floored: true,
          upgraded: true,
        },
        ladder: [
          { profile: 'code.build', outcome: 'inherited', model: 'coder' },
        ],
      },
    },
  })
  renderDrawer({})

  const held = await screen.findByText('Held at the previous effort')
  const raised = screen.getByText('Raised one step by the larger-model benefit')
  expect(
    held.compareDocumentPosition(raised) & Node.DOCUMENT_POSITION_FOLLOWING
  ).toBeTruthy()
})

const tiers = {
  capability: { ...rawDimensions, quality: 1, cost: 0 },
  balanced: rawDimensions,
  cost: { ...rawDimensions, quality: 0.7, cost: 0.3 },
}
const balancedWeights = dimensions
const adaptiveWeights = {
  ...balancedWeights,
  quality: 0.8725 / 1.3,
  cost: 0.1275 / 1.3,
}

// An adaptive request shows the policy used by the four-dimensional comparison.
function adaptiveLog(mode: RouteTraceMode): RouteLog {
  return {
    ...logItem,
    model: 'haiku',
    preference: 'adaptive',
    detail: {
      result: {
        resolved_model: 'haiku',
        model: 'haiku',
        preference: 'adaptive',
        pick: {
          chosen: 'haiku',
          dimensions: adaptiveWeights,
          band: [
            candidate('sonnet', 0.95, 4, 0.45),
            candidate('haiku', 0.93, 1, 0.55),
          ],
        },
      },
      trace: {
        request: { protocol: 'chat', human_turns: 1, text_runes: 30 },
        judgment: 'live',
        validity: { profiles: ['code.build'] },
        mode,
        ladder: [
          {
            profile: 'code.build',
            models: 2,
            outcome: 'compared',
            model: 'haiku',
          },
        ],
      },
    },
  }
}

test('an adaptive request shows its four weights and temperature, between the validity check and the model selection', async () => {
  mockLog(
    adaptiveLog({
      shares: { capability: 0.1, balanced: 0.55, cost: 0.35 },
      position: 1.25,
      weight: 0.1275 / 1.3,
      weights: adaptiveWeights,
      tiers,
    })
  )
  renderDrawer({})

  expect(await screen.findByText('Judged from the request')).toBeVisible()
  const titles = ['Validity check', 'Routing weights', 'Model selection']
  titles.slice(1).forEach((title, index) => {
    expect(
      screen
        .getByText(titles[index])
        .compareDocumentPosition(screen.getByText(title)) &
        Node.DOCUMENT_POSITION_FOLLOWING,
      `${title} comes after ${titles[index]}`
    ).toBeTruthy()
  })
  expect(screen.getByText('Balanced 0.5500')).toBeVisible()
  expect(screen.getByText('Cost first 0.3500')).toBeVisible()
  expect(screen.getByText('Platform preference policies')).toBeVisible()
  expect(
    screen.getByText(
      'Cost first Quality 0.7000, cost 0.3000, capacity 0.1200 and success 0.1800; sampling temperature 0.1200.'
    )
  ).toBeVisible()
  expect(
    screen.getByText('Capacity weight').nextElementSibling
  ).toHaveTextContent('0.0923')
  expect(
    screen.getByText('Sampling temperature').nextElementSibling
  ).toHaveTextContent('0.1200')
  expect(
    screen.getByText('Expected position').nextElementSibling
  ).toHaveTextContent('1.2500')
  expect(screen.getByText('Cost weight').nextElementSibling).toHaveTextContent(
    '0.0981'
  )
  expect(
    screen.getByText('Capability weight').nextElementSibling
  ).toHaveTextContent('0.6712')
  expect(screen.getByText('Preference').nextElementSibling).toHaveTextContent(
    'Decide per request'
  )
})

test('an adaptive request with no usable judgment says the balanced policy applied', async () => {
  mockLog(
    adaptiveLog({
      reason: 'no_answer',
      position: 1,
      weight: 0.07 / 1.3,
      weights: balancedWeights,
      tiers,
    })
  )
  renderDrawer({})

  expect(await screen.findByText('No usable judgment')).toBeVisible()
  expect(
    screen.getByText(
      'The classifier gave no usable answer, so the balanced policy applies.'
    )
  ).toBeVisible()
  expect(screen.getByText('Cost weight').nextElementSibling).toHaveTextContent(
    '0.0538'
  )
  expect(screen.queryByText('Expected position')).not.toBeInTheDocument()
  expect(
    screen.queryByText('Probability of each preference')
  ).not.toBeInTheDocument()
})

test('a deterministic adaptive comparison shows the cost penalty and utility ranking without sampling fields', async () => {
  const log = adaptiveLog({
    shares: { balanced: 1 },
    position: 1,
    cost_scale: 8.5,
    weights: balancedWeights,
    tiers,
  })
  const pick = log.detail?.result?.pick
  if (!pick) throw new Error('the fixture has no comparison')
  pick.cost_scale = 8.5
  pick.quality_scale = 1.25
  pick.band[0].cost_penalty = 0.0338
  mockLog(log)
  renderDrawer({})

  expect(
    await screen.findByRole('columnheader', { name: 'Cost penalty' })
  ).toBeVisible()
  expect(screen.getByRole('columnheader', { name: 'Utility' })).toBeVisible()
  expect(
    screen.getByText(/Quality scale 1\.2500.*\$8\.5 per million tokens/)
  ).toBeVisible()
  expect(
    screen.getByText(/Capacity is the lowest remaining fraction/)
  ).toBeVisible()
  expect(screen.getByText('0.0338')).toBeVisible()
  expect(
    screen.queryByRole('columnheader', { name: 'Probability' })
  ).not.toBeInTheDocument()
  expect(screen.queryByText('Sampling temperature')).not.toBeInTheDocument()
})

test.each([
  {
    fromDifficulty: true,
    text: 'Capability need 0.8333 from task difficulty sets the capability and cost weights.',
  },
  {
    fromDifficulty: false,
    text: 'No task difficulty was available, so the neutral capability need 0.8333 applies.',
  },
])(
  'a balanced comparison with need_from_difficulty $fromDifficulty explains where its capability need came from',
  async ({ fromDifficulty, text }) => {
    const log = adaptiveLog({
      shares: { balanced: 1 },
      position: 1,
      cost_scale: 8.5,
      weights: balancedWeights,
      tiers,
    })
    const pick = log.detail?.result?.pick
    if (!pick) throw new Error('the fixture has no comparison')
    pick.cost_scale = 8.5
    pick.need = 0.8333
    pick.need_from_difficulty = fromDifficulty
    mockLog(log)
    renderDrawer({})

    expect(await screen.findByText(text)).toBeVisible()
  }
)

test('a comparison without a capability need shows no need line', async () => {
  const log = adaptiveLog({
    shares: { balanced: 1 },
    position: 1,
    cost_scale: 8.5,
    weights: balancedWeights,
    tiers,
  })
  mockLog(log)
  renderDrawer({})

  expect(
    await screen.findByRole('columnheader', { name: 'Utility' })
  ).toBeVisible()
  expect(screen.queryByText(/capability need/i)).not.toBeInTheDocument()
})

const legacyPick = {
  chosen: 'sonnet',
  weight: 0.07,
  band: [
    {
      model: 'sonnet',
      score: 0.95,
      price: 4,
      cost_multiplier: 0.5,
      cost: 2,
      channels: 1,
      cost_source: 'expected',
      capacity_premium: 1.25,
      capacity_pressure: 0.8,
      discount: 0.05,
      utility: 0.9,
    },
  ],
}

function legacyComparedLog() {
  return structuredClone({
    ...logItem,
    detail: {
      result: { resolved_model: 'sonnet', model: 'sonnet', pick: legacyPick },
      trace: routedTrace,
    },
  }) as RouteLog
}

test.each([
  { name: 'admin detail', scope: 'all' as const, summary: false },
  { name: 'self detail', scope: 'self' as const, summary: false },
  { name: 'usage summary', scope: 'all' as const, summary: true },
])(
  'a legacy comparison stays readable in the $name without fabricated current metrics',
  async ({ scope, summary }) => {
    const log = legacyComparedLog()
    mockLog(summary ? null : log)
    renderDrawer({ scope, summary: summary ? log.detail?.result : undefined })

    expect(
      await screen.findByRole('columnheader', { name: 'Price discount' })
    ).toBeVisible()
    expect(
      screen.getByRole('columnheader', { name: 'Score after discount' })
    ).toBeVisible()
    expect(
      screen.getByRole('columnheader', { name: 'Capacity premium' })
    ).toBeVisible()
    expect(screen.getByText('Pool pressure 80%')).toBeVisible()
    expect(screen.getByText(/Candidates within 0.0700/)).toBeVisible()
    expect(
      screen.queryByRole('columnheader', { name: 'Cost score' })
    ).not.toBeInTheDocument()
    expect(
      screen.queryByRole('columnheader', { name: 'Probability' })
    ).not.toBeInTheDocument()
  }
)

test('a legacy adaptive policy keeps its numeric cost tiers', async () => {
  const log = adaptiveLog({
    shares: { capability: 0.1, balanced: 0.6, cost: 0.3 },
    position: 1.2,
    weight: 0.116,
    weights: adaptiveWeights,
    tiers,
  })
  const legacy = structuredClone(log) as RouteLog
  if (!legacy.detail?.trace) throw new Error('the fixture has no trace')
  legacy.detail.trace.mode = JSON.parse(
    '{"shares":{"capability":0.1,"balanced":0.6,"cost":0.3},"position":1.2,"weight":0.116,"tiers":{"capability":0,"balanced":0.07,"cost":0.3}}'
  )
  mockLog(legacy)
  renderDrawer({})

  expect(await screen.findByText('Cost preference')).toBeVisible()
  expect(screen.getByText('Platform cost weights')).toBeVisible()
  expect(screen.getByText('Balanced 0.0700')).toBeVisible()
  expect(screen.getByText('Cost weight').nextElementSibling).toHaveTextContent(
    '0.1160'
  )
  expect(screen.queryByText('Quality weight')).not.toBeInTheDocument()
  expect(screen.queryByText('Routing weights')).not.toBeInTheDocument()
})

test('a legacy busy pool explains the reselection instead of calling the model unavailable', async () => {
  mockLog(
    structuredClone({
      ...logItem,
      detail: {
        result: { resolved_model: 'coder', model: 'coder' },
        trace: {
          request: { human_turns: 2, text_runes: 20 },
          judgment: 'cache',
          continuation: {
            previous: 'coder',
            task_change: 0.1,
            threshold: 0.5,
            continued: false,
          },
          previous_pressure: {
            model: 'coder',
            pressure: 0.8,
            knee: 0.6,
            reused: false,
          },
          ladder: [
            {
              profile: 'code.build',
              outcome: 'first_available',
              model: 'coder',
            },
          ],
        },
      },
    }) as RouteLog
  )
  renderDrawer({})

  expect(
    await screen.findByText('Compared again because the pool is busy')
  ).toBeVisible()
  expect(screen.getByText('0.8000 against a knee of 0.6000')).toBeVisible()
  expect(
    screen.queryByText('The previous model can no longer serve')
  ).not.toBeInTheDocument()
  expect(screen.getByText('First servable model in list order')).toBeVisible()
  expect(
    screen.queryByText(/Previous model coder was not reused: pool pressure/)
  ).not.toBeInTheDocument()
})

test('models the conversation failed on are listed as skipped in the model selection', async () => {
  mockLog(
    structuredClone({
      ...logItem,
      detail: {
        result: { resolved_model: 'general', model: 'general' },
        trace: {
          request: { human_turns: 1, text_runes: 4, session: true },
          judgment: 'cache',
          failed_models: ['grok-4.6', 'coder'],
          ladder: [{ outcome: 'first_available', models: 1, model: 'general' }],
        },
      },
    }) as RouteLog
  )
  renderDrawer({})

  expect(
    await screen.findByText(
      'Skipped after failing in this conversation: grok-4.6, coder'
    )
  ).toBeVisible()
})

test('a selection without failed models shows no skipped line', async () => {
  mockLog(routed)
  renderDrawer({})

  await screen.findByText('Chosen')
  expect(
    screen.queryByText(/Skipped after failing in this conversation/)
  ).not.toBeInTheDocument()
})

test('a channel-capacity comparison omits historical request counts and explains its capacity', async () => {
  mockLog(routed)
  renderDrawer({})

  await screen.findByText('Chosen')
  expect(
    screen.queryByRole('columnheader', { name: 'Requests' })
  ).not.toBeInTheDocument()
  expect(
    screen.queryByRole('columnheader', { name: 'Samples' })
  ).not.toBeInTheDocument()
  expect(screen.getByRole('columnheader', { name: 'TTFT' })).toBeVisible()
  expect(
    screen.queryByRole('columnheader', { name: 'TTFT score' })
  ).not.toBeInTheDocument()
  expect(
    screen.queryByRole('columnheader', { name: 'TTFT penalty' })
  ).not.toBeInTheDocument()
  expect(
    screen.getByText(
      'Capacity is the lowest remaining fraction of configured RPM, TPM and in-flight limits. Scheduler and affinity use their concrete channel; native estimates use first-attempt probabilities. No effective limit or estimate means full capacity; an exhausted pool means none.'
    )
  ).toBeVisible()
})

test('a historical request-share comparison keeps its request evidence', async () => {
  const historical = structuredClone(routed) as RouteLog
  const band = historical.detail?.result?.pick?.band
  if (!band?.[0] || !band[1]) throw new Error('the fixture has no candidates')
  band[0].requests = 0
  band[1].requests = 1
  mockLog(historical)
  renderDrawer({})

  await screen.findByText('Chosen')
  expect(screen.getByRole('columnheader', { name: 'Requests' })).toBeVisible()
  expect(
    screen.queryByRole('columnheader', { name: 'Samples' })
  ).not.toBeInTheDocument()
  const chosenRow = screen.getByText('Chosen').closest('tr') as HTMLElement
  expect(within(chosenRow).getByText('0')).toBeVisible()
  expect(
    screen.getByText(
      'Capacity is one minus the request share. Success adds four prior successes to the measured outcomes.'
    )
  ).toBeVisible()
})

test('a comparison with measured TTFT shows each model’s time', async () => {
  const measured = structuredClone(routed) as RouteLog
  const band = measured.detail?.result?.pick?.band
  if (!band?.[0] || !band[1]) throw new Error('the fixture has no candidates')
  band[0].ttft_ms = 800
  band[0].ttft_samples = 20
  band[1].ttft_ms = 1600
  band[1].ttft_samples = 20
  if (!measured.detail?.result?.pick) throw new Error('the fixture has no pick')
  measured.detail.result.pick.ttft_reference_ms = 800
  measured.detail.result.pick.ttft_penalty = 0.15
  mockLog(measured)
  renderDrawer({})

  await screen.findByText('Chosen')
  const chosenRow = screen.getByText('Chosen').closest('tr') as HTMLElement
  expect(within(chosenRow).getByText('0.8 s')).toBeVisible()
  const otherRow = screen.getByText('haiku').closest('tr') as HTMLElement
  expect(within(otherRow).getByText('1.6 s')).toBeVisible()
  expect(within(otherRow).queryByText('0.6000')).not.toBeInTheDocument()
  expect(
    screen.getByText(
      'TTFT score is the fastest TTFT 0.8 s divided by each model’s own; a model loses (1 - score) times the latency weight 0.1500.'
    )
  ).toBeVisible()
})

test('a model with no measured TTFT sorts last in both directions like the dash it shows', async () => {
  const user = userEvent.setup()
  const unmeasured = structuredClone(routed) as RouteLog
  const band = unmeasured.detail?.result?.pick?.band
  if (!band?.[0] || !band[1]) throw new Error('the fixture has no candidates')
  band[0].ttft_ms = 2400
  band[1].ttft_ms = 0
  mockLog(unmeasured)
  renderDrawer({})

  const models = () =>
    screen
      .getAllByRole('row')
      .slice(1)
      .map((row) => row.querySelector('span.font-mono')?.textContent)

  await screen.findByText('Chosen')
  const otherRow = screen.getByText('haiku').closest('tr') as HTMLElement
  expect(within(otherRow).getByText('-')).toBeVisible()
  await user.click(screen.getByRole('button', { name: 'TTFT' }))
  expect(models()).toEqual(['sonnet', 'haiku'])
  await user.click(screen.getByRole('button', { name: 'TTFT: Descending' }))
  expect(models()).toEqual(['sonnet', 'haiku'])
})

test('a compacted current comparison states its retained count and omitted probability', async () => {
  const compacted = structuredClone(routed) as RouteLog
  if (!compacted.detail) throw new Error('the fixture has no detail')
  compacted.detail.truncated = {
    collections: {
      'result.pick.band': {
        total: 4,
        kept: 2,
        omitted_probability: 0.25,
      },
      'trace.ladder': { total: 3, kept: 1 },
      'trace.ladder.skipped': { total: 8, kept: 0 },
    },
  }
  if (!compacted.detail.trace?.ladder?.[0]) {
    throw new Error('the fixture has no ladder step')
  }
  compacted.detail.trace.ladder[0].skipped = []
  compacted.detail.trace.ladder[0].skipped_more = 2
  mockLog(compacted)
  renderDrawer({})

  expect(
    await screen.findByText(
      'Showing 2 of 4 compared models; omitted sampling probability 0.2500.'
    )
  ).toBeVisible()
  expect(screen.getByText('Chosen')).toBeVisible()
  expect(
    screen.getByText(
      'Some routing details were omitted or shortened to fit the log.'
    )
  ).toBeVisible()
  expect(screen.getByText('trace.ladder: 1/3')).toBeVisible()
  expect(screen.getByText('trace.ladder.skipped: 0/8')).toBeVisible()
  expect(screen.getByText('and 2 more')).toBeVisible()
})

test('partial current data omits unavailable algorithm fields instead of inventing zeros', async () => {
  const partial = structuredClone(routed) as RouteLog
  if (!partial.detail?.result?.pick) throw new Error('the fixture has no pick')
  partial.detail.result.pick.dimensions = null
  mockLog(partial)
  renderDrawer({})

  expect(await screen.findByText('Result')).toBeVisible()
  expect(screen.getAllByText('sonnet').length).toBeGreaterThan(0)
  expect(
    screen.queryByRole('columnheader', { name: 'Cost score' })
  ).not.toBeInTheDocument()
  expect(screen.queryByText('NaN')).not.toBeInTheDocument()
})

test('an empty stored detail says that no process was stored', async () => {
  mockLog({ ...logItem, detail: {} })
  renderDrawer({})

  expect(
    await screen.findByText(
      'No routing process details were stored for this request'
    )
  ).toBeVisible()
  expect(screen.queryByText('Routed to')).not.toBeInTheDocument()
})

test('the comparison drawer uses the wide desktop layout for all evidence columns', async () => {
  mockLog(routed)
  renderDrawer({})

  await screen.findByText('Chosen')
  expect(document.querySelector('[data-slot=sheet-content]')).toHaveClass(
    'sm:max-w-4xl'
  )
})

test('with no request selected the drawer stays closed and asks for nothing', () => {
  const get = mockLog(routed)
  renderDrawer({ requestId: '' })

  expect(screen.queryByText('Routing process')).not.toBeInTheDocument()
  expect(get).not.toHaveBeenCalled()
})

test('the comparison keeps the utility ranking until a metric header is clicked, and a second click reverses it', async () => {
  const user = userEvent.setup()
  const compacted = structuredClone(routed) as RouteLog
  const band = compacted.detail?.result?.pick?.band
  if (!band?.[0] || !band[1]) throw new Error('the fixture has no candidates')
  band[0].capacity = 0.2
  band[1].capacity = 0.9
  mockLog(compacted)
  renderDrawer({})

  const models = () =>
    screen
      .getAllByRole('row')
      .slice(1)
      .map((row) => row.querySelector('span.font-mono')?.textContent)

  await screen.findByText('Chosen')
  // 默认按效用分降序：sonnet 0.95 在前。
  expect(models()).toEqual(['sonnet', 'haiku'])

  await user.click(screen.getByRole('button', { name: 'Capacity' }))
  expect(models()).toEqual(['haiku', 'sonnet'])

  await user.click(screen.getByRole('button', { name: 'Capacity: Descending' }))
  expect(models()).toEqual(['sonnet', 'haiku'])

  // 第三次点击回到默认效用分排序，且被选中的行不随排序变化。
  await user.click(screen.getByRole('button', { name: 'Capacity: Ascending' }))
  expect(models()).toEqual(['sonnet', 'haiku'])
  expect(screen.getAllByText('Chosen')).toHaveLength(1)
})

test('clicking a metric with tied values keeps the utility ranking in both directions', async () => {
  const user = userEvent.setup()
  const tied = structuredClone(routed) as RouteLog
  const band = tied.detail?.result?.pick?.band
  if (!band?.[0] || !band[1]) throw new Error('the fixture has no candidates')
  band[0].success = 0.96
  band[1].success = 0.96
  mockLog(tied)
  renderDrawer({})

  const models = () =>
    screen
      .getAllByRole('row')
      .slice(1)
      .map((row) => row.querySelector('span.font-mono')?.textContent)

  await screen.findByText('Chosen')
  await user.click(screen.getByRole('button', { name: 'Success' }))
  expect(models()).toEqual(['sonnet', 'haiku'])
  await user.click(screen.getByRole('button', { name: 'Success: Descending' }))
  expect(models()).toEqual(['sonnet', 'haiku'])

  // 异常 JSON 缺失 utility 时，非有限的效用分排在有效效用分之后。
  ;(band[0] as { utility?: unknown }).utility = undefined
  await user.click(screen.getByRole('button', { name: 'Success: Ascending' }))
  await user.click(screen.getByRole('button', { name: 'Success' }))
  expect(models()).toEqual(['haiku', 'sonnet'])
})

test('compared cost sorting follows the values displayed in the compared cost column', async () => {
  const user = userEvent.setup()
  const priced = structuredClone(routed) as RouteLog
  const band = priced.detail?.result?.pick?.band
  if (!band?.[0] || !band[1]) throw new Error('the fixture has no candidates')
  band[0].cost = 0.1
  band[0].cost_multiplier = 0
  band[1].cost = 2
  band[1].cost_multiplier = 1
  mockLog(priced)
  renderDrawer({})

  const models = () =>
    screen
      .getAllByRole('row')
      .slice(1)
      .map((row) => row.querySelector('span.font-mono')?.textContent)

  await screen.findByText('Chosen')
  await user.click(screen.getByRole('button', { name: 'Compared cost' }))
  // sonnet 显示用户价格 $4；haiku 显示比较成本 $2。
  expect(models()).toEqual(['sonnet', 'haiku'])
})

test('non-finite metric values sort last in both directions, and switching requests resets the sort', async () => {
  const user = userEvent.setup()
  const broken = structuredClone(routed) as RouteLog
  const band = broken.detail?.result?.pick?.band
  if (!band?.[0] || !band[1]) throw new Error('the fixture has no candidates')
  band[0].cost = 0.5
  band[0].cost_multiplier = 0.125
  ;(band[0] as { capacity?: unknown }).capacity = null
  band[1].cost = 2
  band[1].cost_multiplier = 1
  band[1].capacity = 0.8

  const next = legacyComparedLog()
  if (!next.detail?.result?.pick) throw new Error('legacy fixture has no pick')
  next.detail.result.pick.band = [
    {
      model: 'sonnet',
      score: 0.95,
      price: 1,
      discount: 0.05,
      utility: 0.9,
    },
    {
      model: 'haiku',
      score: 0.93,
      price: 4,
      discount: 0.05,
      utility: 0.88,
    },
  ]

  vi.spyOn(api, 'get').mockImplementation(async (url: string) => ({
    data: {
      success: true,
      data: url.endsWith('/req-2') ? next : broken,
    },
  }))

  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
  client.setQueryData(['auto-route-log', 'all', 'req-2'], next)
  const { rerender } = render(
    <QueryClientProvider client={client}>
      <RouteProcessDrawer requestId='req-1' onClose={() => undefined} />
    </QueryClientProvider>
  )

  const models = () =>
    screen
      .getAllByRole('row')
      .slice(1)
      .map((row) => row.querySelector('span.font-mono')?.textContent)

  await screen.findByText('Chosen')
  await user.click(screen.getByRole('button', { name: 'Capacity' }))
  expect(models()).toEqual(['haiku', 'sonnet'])
  await user.click(screen.getByRole('button', { name: 'Capacity: Descending' }))
  expect(models()).toEqual(['haiku', 'sonnet'])

  // 先按比较成本降序排好（haiku $2 在前），切换到无比较成本列的旧版日志后应回到效用分顺序（sonnet 在前）。
  await user.click(screen.getByRole('button', { name: 'Compared cost' }))
  expect(models()).toEqual(['haiku', 'sonnet'])

  rerender(
    <QueryClientProvider client={client}>
      <RouteProcessDrawer requestId='req-2' onClose={() => undefined} />
    </QueryClientProvider>
  )
  await screen.findByRole('columnheader', { name: 'Price discount' })
  expect(models()).toEqual(['sonnet', 'haiku'])
})

test('a failed initial attempt shows a red indicator and a clickable error under the model that opens usage logs for the request', async () => {
  const user = userEvent.setup()
  const onClose = vi.fn()
  const retriedLog: RouteLog = {
    ...logItem,
    request_id: 'req-retry-1',
    outcome: 'routed',
    model: 'glm-5.3-flash',
    effort: 'high',
    detail: {
      result: {
        resolved_model: 'glm-5.3-flash',
        model: 'glm-5.3-flash',
        profile: 'code.build',
        source: 'jev',
        preference: 'balanced',
        effort: 'high',
        effort_in_body: true,
        effort_action: 'set',
        applied_effort: 'high',
        decision: routed.detail?.result?.decision,
        pick: {
          chosen: 'deepseek-v4.1-flash-1017',
          dimensions,
          band: [
            candidate('deepseek-v4.1-flash-1017', 0.95, 2, 0.7),
            candidate('glm-5.3-flash', 0.92, 1, 0.3),
          ],
        },
      },
      trace: {
        ...routedTrace,
        ladder: [
          {
            profile: 'code.build',
            models: 2,
            outcome: 'compared',
            model: 'deepseek-v4.1-flash-1017',
          },
        ],
      },
      attempts: [
        {
          retry_index: 0,
          route: {
            profile: 'code.build',
            model: 'deepseek-v4.1-flash-1017',
            effort: 'high',
          },
          resolved_model: 'deepseek-v4.1-flash-1017',
          status: 'failed',
          ladder: [
            {
              profile: 'code.build',
              models: 2,
              outcome: 'compared',
              model: 'deepseek-v4.1-flash-1017',
            },
          ],
        },
        {
          retry_index: 1,
          route: {
            profile: 'code.build',
            model: 'glm-5.3-flash',
            effort: 'high',
          },
          resolved_model: 'glm-5.3-flash',
          status: 'succeeded',
          ladder: [
            {
              profile: 'code.build',
              models: 2,
              outcome: 'compared',
              model: 'glm-5.3-flash',
              skipped: [
                {
                  model: 'deepseek-v4.1-flash-1017',
                  score: 0.95,
                  reason: 'unavailable',
                },
              ],
            },
          ],
        },
      ],
    },
  }
  mockLog(retriedLog)
  renderDrawer({ requestId: 'req-retry-1', onClose })

  const failedStepModel = await screen.findByText('→ deepseek-v4.1-flash-1017')
  expect(failedStepModel).toHaveClass('text-destructive')

  // 重试 #1 的模型已在基准候选表内，不再单独渲染榜单行，只并入这张表。
  expect(screen.queryByText('→ glm-5.3-flash')).not.toBeInTheDocument()

  // 重试并入基准候选表：失败模型标红并带 error，成功模型保留 Chosen 徽标。
  expect(screen.queryByText('Failed')).not.toBeInTheDocument()
  expect(screen.getByText('Chosen')).toBeVisible()
  const failedBandRow = screen
    .getAllByRole('row')
    .find((row) => row.textContent?.includes('deepseek-v4.1-flash-1017'))
  expect(failedBandRow).toHaveClass('bg-destructive/10')

  const errorButtons = screen.getAllByRole('button', {
    name: 'View error in usage logs',
  })
  expect(errorButtons.length).toBeGreaterThanOrEqual(1)
  expect(errorButtons[0]).toHaveTextContent('error')

  await user.click(errorButtons[0])
  expect(onClose).toHaveBeenCalledTimes(1)
  expect(navigate).toHaveBeenCalledWith({
    to: '/usage-logs/$section',
    params: { section: 'common' },
    search: { requestId: 'req-retry-1' },
  })
})

test('when an inherited route fails and retries by comparing models, both attempts and the final failure state are shown', async () => {
  const allFailedLog: RouteLog = {
    ...logItem,
    request_id: 'req-all-failed',
    outcome: 'failed',
    model: '',
    effort: '',
    detail: {
      result: {
        resolved_model: 'deepseek-v4.1-flash-1017',
        model: 'deepseek-v4.1-flash-1017',
        source: 'inherit',
        preference: 'balanced',
      },
      trace: {
        request: {
          protocol: 'chat',
          human_turns: 2,
          text_runes: 20,
          session: true,
        },
        judgment: 'session',
      },
      error: 'upstream timeout',
      attempts: [
        {
          retry_index: 0,
          route: { model: 'deepseek-v4.1-flash-1017' },
          resolved_model: 'deepseek-v4.1-flash-1017',
          status: 'failed',
        },
        {
          retry_index: 1,
          route: { profile: 'code', model: 'glm-5.3-flash' },
          resolved_model: 'glm-5.3-flash',
          status: 'failed',
          ladder: [
            {
              profile: 'code',
              models: 1,
              outcome: 'first_available',
              model: 'glm-5.3-flash',
            },
          ],
        },
      ],
    },
  }
  mockLog(allFailedLog)
  renderDrawer({ requestId: 'req-all-failed' })

  expect(await screen.findByText('→ deepseek-v4.1-flash-1017')).toHaveClass(
    'text-destructive'
  )
  expect(screen.getByText('→ glm-5.3-flash')).toHaveClass('text-destructive')
  // inherit 首轮没有候选表，两个失败尝试各带一个 error 入口。
  expect(
    screen.getAllByRole('button', { name: 'View error in usage logs' })
  ).toHaveLength(2)
  expect(screen.getByText('upstream timeout')).toBeVisible()
  expect(screen.queryByText('Routed to')).not.toBeInTheDocument()
})

test('minimal fallback detail without trace still renders attempts, and compacted ladders keep the candidate table without crashing on malformed entries', async () => {
  const minimalFallbackLog: RouteLog = {
    ...logItem,
    request_id: 'req-minimal-attempts',
    outcome: 'routed',
    model: 'glm-5.3-flash',
    detail: {
      result: {
        resolved_model: 'glm-5.3-flash',
        model: 'glm-5.3-flash',
        pick: {
          chosen: 'deepseek-v4.1-flash-1017',
          dimensions,
          band: [
            candidate('deepseek-v4.1-flash-1017', 0.95, 2, 0.7),
            candidate('glm-5.3-flash', 0.92, 1, 0.3),
          ],
        },
      },
      attempts: [
        {
          retry_index: 0,
          route: undefined as unknown as { model: string },
          resolved_model: 'deepseek-v4.1-flash-1017',
          status: 'failed',
        },
        {
          retry_index: 1,
          route: { model: 'glm-5.3-flash' },
          resolved_model: 'glm-5.3-flash',
          status: 'succeeded',
        },
      ],
      truncated: {
        fields: ['attempts.ladder', 'trace.ladder'],
      },
    },
  }
  mockLog(minimalFallbackLog)
  renderDrawer({ requestId: 'req-minimal-attempts' })

  expect(await screen.findByText('Model selection')).toBeVisible()
  expect(screen.getByText('→ deepseek-v4.1-flash-1017')).toHaveClass(
    'text-destructive'
  )
  expect(screen.getByText('Retry #1')).toBeVisible()
  expect(screen.getByText('Chosen')).toBeVisible()
  const failedRow = screen
    .getAllByRole('row')
    .find((row) => row.textContent?.includes('deepseek-v4.1-flash-1017'))
  expect(failedRow).toHaveClass('bg-destructive/10')
})

test('non-array pick.band in corrupted detail does not crash selection rendering', async () => {
  const corruptedBandLog: RouteLog = {
    ...logItem,
    request_id: 'req-corrupted-band',
    outcome: 'routed',
    model: 'glm-5.3-flash',
    detail: {
      result: {
        resolved_model: 'glm-5.3-flash',
        model: 'glm-5.3-flash',
        pick: {
          chosen: 'sonnet',
          dimensions,
          band: { length: 1 } as unknown as ReturnType<typeof candidate>[],
        },
      },
      trace: routedTrace,
      attempts: [
        {
          retry_index: 0,
          route: { profile: 'code.build', model: 'sonnet' },
          resolved_model: 'sonnet',
          status: 'succeeded',
        },
      ],
    },
  }
  mockLog(corruptedBandLog)
  renderDrawer({ requestId: 'req-corrupted-band' })

  expect(await screen.findByText('Model selection')).toBeVisible()
  expect(screen.getByText('Routed to')).toBeVisible()
})

test('an autorouterd decision shows its classification, comparison and version like the built-in algorithm', async () => {
  mockLog({
    ...logItem,
    judgment: 'remote',
    source: 'remote',
    detail: {
      result: {
        model: 'sonnet',
        resolved_model: 'sonnet',
        source: 'remote',
        strategy_id: 'autorouterd',
        strategy_latency_ms: 430,
      },
      trace: {
        request: { protocol: 'anthropic', human_turns: 2, text_runes: 80 },
        judgment: 'remote',
        ladder: [
          {
            profile: 'code.build',
            models: 2,
            outcome: 'compared',
            model: 'sonnet',
          },
        ],
      },
      decisions: [
        {
          model: 'sonnet',
          effort_mode: 'set',
          effort: 'high',
          score: 0.8,
          reason: 'jev',
        },
        {
          model: 'haiku',
          effort_mode: 'set',
          effort: 'high',
          score: 0.7,
          reason: 'utility_runner_up',
        },
      ],
      attempts: [
        { retry_index: 0, route: { model: 'sonnet' }, status: 'succeeded' },
      ],
      strategy_trace: {
        schema: 'autorouterd.trace/v1',
        build: 'a968e090c',
        config: '9c41e2d0',
        catalog_version: 'cat-1',
        ranking: '2026-12-14T07:36:49Z',
        elapsed_ms: 412,
        judgment: 'live',
        source: 'jev',
        jev_latency_ms: 388,
        jev: { model: 'jev-mock' },
        decision: routed.detail?.result?.decision,
        trace: {
          ...routedTrace,
          ladder: [
            {
              profile: 'code.build',
              models: 39,
              outcome: 'compared',
              model: 'sonnet',
              skipped: [
                { model: 'opus', score: 0.97, reason: 'not_candidate' },
              ],
            },
          ],
        },
        pick: { ...routed.detail?.result?.pick, band_total: 115 },
        route: {
          profile: 'code.build',
          model: 'sonnet',
          effort: 'high',
          effort_mode: 'set',
        },
      },
    },
  })
  renderDrawer({})

  expect(await screen.findByText('Classified just now')).toBeVisible()
  expect(screen.getByText('Validity check')).toBeVisible()
  expect(screen.getByText('388 ms')).toBeVisible()
  const chosenRow = (await screen.findByText('Chosen')).closest('tr')
  expect(within(chosenRow as HTMLElement).getByText('sonnet')).toBeVisible()
  expect(screen.getByText('a968e090c')).toBeVisible()
  expect(screen.getByText('9c41e2d0')).toBeVisible()
  expect(screen.getByText('412 ms')).toBeVisible()
  expect(screen.getByText('Strategy Top-K candidates')).toBeVisible()
})
