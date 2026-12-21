import { defineComponent, h, type PropType } from "vue";
import { cleanup, fireEvent, render, waitFor } from "@testing-library/vue";
import { createPinia } from "pinia";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import type { AdminGroup, CodexModelsManifestConfig } from "@/types";
import GroupsView from "@/views/admin/GroupsView.vue";

const {
  listGroups,
  getModelAllowlistCandidates,
  updateGroup,
  createGroup,
  getUsageSummary,
  getCapacitySummary,
  getLiveCapability,
} = vi.hoisted(() => ({
  listGroups: vi.fn(),
  getModelAllowlistCandidates: vi.fn(),
  updateGroup: vi.fn(),
  createGroup: vi.fn(),
  getUsageSummary: vi.fn(),
  getCapacitySummary: vi.fn(),
  getLiveCapability: vi.fn(),
}));

const authState = vi.hoisted(() => ({ isSimpleMode: false }));

vi.mock("@/api/admin", () => ({
  adminAPI: {
    groups: {
      list: listGroups,
      getAll: vi.fn(),
      getModelAllowlistCandidates,
      getUsageSummary,
      getCapacitySummary,
      getLiveCapability,
      create: createGroup,
      update: updateGroup,
      delete: vi.fn(),
      duplicate: vi.fn(),
      updateSortOrder: vi.fn(),
    },
    accounts: {
      list: vi.fn(),
      getById: vi.fn(),
    },
  },
}));

vi.mock("@/stores/auth", () => ({
  useAuthStore: () => authState,
}));

vi.mock("@/stores/app", () => ({
  useAppStore: () => ({
    showError: vi.fn(),
    showSuccess: vi.fn(),
  }),
}));

vi.mock("@/stores/onboarding", () => ({
  useOnboardingStore: () => ({
    isCurrentStep: vi.fn(() => false),
    nextStep: vi.fn(),
  }),
}));

vi.mock("vue-i18n", async () => {
  const actual = await vi.importActual<typeof import("vue-i18n")>("vue-i18n");
  return {
    ...actual,
    useI18n: () => ({ t: (key: string) => key }),
  };
});

const sourceGroup = {
  id: 42,
  name: "OpenAI",
  description: null,
  platform: "openai",
  rate_multiplier: 1,
  rpm_limit: 0,
  is_exclusive: false,
  status: "active",
  subscription_type: "standard",
  daily_limit_usd: null,
  weekly_limit_usd: null,
  monthly_limit_usd: null,
  total_limit_usd: null,
  long_context_pricing_enabled: true,
  force_openai_fast: false,
  force_openai_ultrafast: false,
  free_openai_fast: false,
  free_openai_ultrafast: false,
  model_pricing: [],
  profit_control_enabled: false,
  profit_min_margin: 0,
  profit_safety_buffer: 0,
  allow_image_generation: false,
  allow_batch_image_generation: false,
  image_rate_independent: false,
  image_rate_multiplier: 1,
  batch_image_discount_multiplier: 0.5,
  batch_image_hold_multiplier: 0.6,
  image_price_1k: null,
  image_price_2k: null,
  image_price_4k: null,
  image_price_8k: null,
  video_rate_independent: false,
  video_rate_multiplier: 1,
  video_price_480p: null,
  video_price_720p: null,
  video_price_1080p: null,
  web_search_price_per_call: null,
  search_price_per_1k: null,
  audio_realtime_price_per_min: null,
  audio_tts_price_per_million_chars: null,
  audio_stt_price_per_hour: null,
  peak_rate_enabled: false,
  peak_start: "",
  peak_end: "",
  peak_rate_multiplier: 1,
  claude_code_only: false,
  fallback_group_id: null,
  fallback_group_id_on_invalid_request: null,
  allow_messages_dispatch: false,
  allow_live: false,
  require_oauth_only: false,
  require_privacy_set: false,
  created_at: "2026-09-05T00:00:00Z",
  updated_at: "2026-09-05T00:00:00Z",
  model_routing: null,
  model_routing_enabled: false,
  mcp_xml_inject: true,
  supported_model_scopes: [],
  account_count: 1,
  active_account_count: 1,
  rate_limited_account_count: 0,
  model_allowlist: undefined,
  codex_models_manifest_config: {
    enabled: false,
    account_ids: [],
    fallback_to_scheduler: false,
  },
  sort_order: 10,
} satisfies AdminGroup;

const AppLayoutStub = defineComponent({
  template: "<main><slot /></main>",
});

const TablePageLayoutStub = defineComponent({
  template: '<section><slot name="filters" /><slot name="table" /><slot name="pagination" /></section>',
});

const DataTableStub = defineComponent({
  props: {
    data: { type: Array, default: () => [] },
  },
  template: '<div><div v-if="data.length"><slot name="cell-actions" :row="data[0]" /></div></div>',
});

const BaseDialogStub = defineComponent({
  props: {
    show: { type: Boolean, default: false },
  },
  template: '<div v-if="show"><slot /><slot name="footer" /></div>',
});

const CodexManifestAccountsFieldStub = defineComponent({
  name: "CodexManifestAccountsField",
  props: {
    modelValue: {
      type: Object as PropType<CodexModelsManifestConfig>,
      required: true,
    },
  },
  emits: ["update:modelValue"],
  setup(props, { emit, expose }) {
    expose({ validate: () => true, resetValidation: () => undefined });
    return () =>
      h("div", { "data-testid": "codex-manifest-field" }, [
        h(
          "output",
          { "data-testid": "codex-manifest-value" },
          JSON.stringify(props.modelValue),
        ),
        h(
          "button",
          {
            type: "button",
            "data-testid": "codex-manifest-enable",
            onClick: () =>
              emit("update:modelValue", {
                ...props.modelValue,
                enabled: true,
              }),
          },
          "enable",
        ),
        h(
          "button",
          {
            type: "button",
            "data-testid": "codex-manifest-select-account",
            onClick: () =>
              emit("update:modelValue", {
                ...props.modelValue,
                account_ids: [17],
              }),
          },
          "select account",
        ),
      ]);
  },
});

const mountView = () =>
  render(GroupsView, {
    global: {
      plugins: [createPinia()],
      stubs: {
        AppLayout: AppLayoutStub,
        TablePageLayout: TablePageLayoutStub,
        DataTable: DataTableStub,
        Pagination: true,
        BaseDialog: BaseDialogStub,
        ConfirmDialog: true,
        EmptyState: true,
        Select: defineComponent({
          props: ['modelValue', 'options'],
          emits: ['update:modelValue'],
          template: `<select :value="modelValue" @change="$emit('update:modelValue', $event.target.value)"><option v-for="option in options" :key="option.value" :value="option.value">{{ option.label }}</option></select>`,
        }),
        PlatformIcon: true,
        Icon: true,
        GroupCapacityBadge: true,
        GroupRateMultipliersModal: true,
        GroupRPMOverridesModal: true,
        CodexManifestAccountsField: CodexManifestAccountsFieldStub,
        PricingEntryCard: true,
        VueDraggable: true,
      },
    },
  });

describe("GroupsView gateway settings", () => {
  afterEach(cleanup);

  beforeEach(() => {
    authState.isSimpleMode = false;
    localStorage.clear();
    listGroups.mockReset();
    getModelAllowlistCandidates.mockReset();
    updateGroup.mockReset();
    createGroup.mockReset();
    getUsageSummary.mockReset();
    getCapacitySummary.mockReset();
    getLiveCapability.mockReset();

    listGroups.mockResolvedValue({
      items: [sourceGroup],
      total: 1,
      page: 1,
      page_size: 20,
      pages: 1,
    });
    getModelAllowlistCandidates.mockResolvedValue([]);
    updateGroup.mockResolvedValue(sourceGroup);
    createGroup.mockResolvedValue(sourceGroup);
    getUsageSummary.mockResolvedValue([]);
    getCapacitySummary.mockResolvedValue([]);
    getLiveCapability.mockResolvedValue({ supported: false });
  });

  it("saves mutually exclusive force tiers and independent free tiers", async () => {
    const view = mountView();
    await fireEvent.click(await view.findByRole("button", { name: "common.edit" }));
    await fireEvent.click(view.getByTestId("edit-force-openai-fast"));
    await fireEvent.click(view.getByTestId("edit-force-openai-ultrafast"));
    expect(view.getByTestId("edit-force-openai-fast").getAttribute("aria-checked")).toBe("false");
    await fireEvent.click(view.getByTestId("edit-free-openai-fast"));
    await fireEvent.click(view.getByTestId("edit-free-openai-ultrafast"));
    await fireEvent.click(view.getByRole("button", { name: "common.update" }));
    await waitFor(() => expect(updateGroup).toHaveBeenCalled());
    expect(updateGroup.mock.calls[0][1]).toMatchObject({
      force_openai_fast: false,
      force_openai_ultrafast: true,
      free_openai_fast: true,
      free_openai_ultrafast: true,
    });
  });

  it("saves independent image and video rates for a multimodal group", async () => {
    const view = mountView();
    await fireEvent.click(await view.findByRole("button", { name: "admin.groups.createGroup" }));
    await fireEvent.update(view.container.querySelector('[data-tour="group-form-platform"]')!, "multimodal");
    await fireEvent.update(view.container.querySelector('[data-tour="group-form-multiplier"]')!, "0.1");
    await fireEvent.click(view.getByTestId("create-multimodal-image-independent"));
    await fireEvent.update(view.getByTestId("create-multimodal-image-rate"), "0.3");
    await fireEvent.click(view.getByTestId("create-multimodal-video-independent"));
    await fireEvent.update(view.getByTestId("create-multimodal-video-rate"), "0.4");
    await fireEvent.update(view.getByPlaceholderText("admin.groups.enterGroupName"), "Multimodal");
    await fireEvent.submit(view.container.querySelector("#create-group-form")!);

    await waitFor(() => expect(createGroup).toHaveBeenCalledWith(expect.objectContaining({
      platform: "multimodal",
      rate_multiplier: 0.1,
      image_rate_independent: true,
      image_rate_multiplier: 0.3,
      video_rate_independent: true,
      video_rate_multiplier: 0.4,
    })));
  });

  it("loads and preserves separate multimodal rates when editing a group", async () => {
    listGroups.mockResolvedValueOnce({
      items: [{
        ...sourceGroup,
        platform: "multimodal",
        rate_multiplier: 0.1,
        image_rate_independent: true,
        image_rate_multiplier: 0.3,
        video_rate_independent: true,
        video_rate_multiplier: 0.4,
      }],
      total: 1,
      page: 1,
      page_size: 20,
      pages: 1,
    });
    const view = mountView();
    await fireEvent.click(await view.findByRole("button", { name: "common.edit" }));
    expect((view.getByTestId("edit-multimodal-image-rate") as HTMLInputElement).value).toBe("0.3");
    expect((view.getByTestId("edit-multimodal-video-rate") as HTMLInputElement).value).toBe("0.4");
    await fireEvent.submit(view.container.querySelector("#edit-group-form")!);

    await waitFor(() => expect(updateGroup).toHaveBeenCalledWith(42, expect.objectContaining({
      rate_multiplier: 0.1,
      image_rate_independent: true,
      image_rate_multiplier: 0.3,
      video_rate_independent: true,
      video_rate_multiplier: 0.4,
    })));
  });

  it('creates Grok safety fees disabled by default and preserves eight decimal places', async () => {
    const view = mountView();
    await fireEvent.click(await view.findByRole('button', { name: 'admin.groups.createGroup' }));
    const platformInput = view.container.querySelector('[data-tour="group-form-platform"]')!;
    await fireEvent.update(platformInput, 'grok');
    const enabled = view.getByTestId('create-grok-safety-fee-enabled') as HTMLInputElement;
    expect(enabled.checked).toBe(false);
    const fee = view.getByTestId('create-grok-safety-fee') as HTMLInputElement;
    expect(fee.value).toBe('');
    expect(fee.step).toBe('0.00000001');
    await fireEvent.click(enabled);
    await fireEvent.update(fee, '0.12345678');
    await fireEvent.update(view.getByPlaceholderText('admin.groups.enterGroupName'), 'Grok safety');
    await fireEvent.submit(view.container.querySelector('#create-group-form')!);
    await waitFor(() => expect(createGroup).toHaveBeenCalledWith(expect.objectContaining({
      platform: 'grok', grok_safety_fee_enabled: true, grok_safety_fee: 0.12345678,
    })));
  });

  it('loads Grok safety fee and explicitly clears an empty amount', async () => {
    listGroups.mockResolvedValueOnce({ items: [{ ...sourceGroup, platform: 'grok', grok_safety_fee_enabled: true, grok_safety_fee: 0.12345678 }], total: 1, page: 1, page_size: 20, pages: 1 });
    const view = mountView();
    await fireEvent.click(await view.findByRole('button', { name: 'common.edit' }));
    expect((view.getByTestId('edit-grok-safety-fee-enabled') as HTMLInputElement).checked).toBe(true);
    const fee = view.getByTestId('edit-grok-safety-fee') as HTMLInputElement;
    expect(fee.value).toBe('0.12345678');
    await fireEvent.update(fee, '');
    await fireEvent.submit(view.container.querySelector('#edit-group-form')!);
    await waitFor(() => expect(updateGroup).toHaveBeenCalledWith(42, expect.objectContaining({
      grok_safety_fee_enabled: true, grok_safety_fee: -1,
    })));
  });

  it('does not retain Grok fees after switching the creation platform', async () => {
    const view = mountView();
    await fireEvent.click(await view.findByRole('button', { name: 'admin.groups.createGroup' }));
    const platformInput = view.container.querySelector('[data-tour="group-form-platform"]')!;
    await fireEvent.update(platformInput, 'grok');
    await fireEvent.click(view.getByTestId('create-grok-safety-fee-enabled'));
    await fireEvent.update(view.getByTestId('create-grok-safety-fee'), '0.5');
    await fireEvent.update(platformInput, 'composite');
    expect(view.queryByTestId('create-grok-safety-fee')).toBeNull();
    await fireEvent.update(platformInput, 'grok');
    expect((view.getByTestId('create-grok-safety-fee-enabled') as HTMLInputElement).checked).toBe(false);
    expect((view.getByTestId('create-grok-safety-fee') as HTMLInputElement).value).toBe('');
  });

  it("preserves consecutive child updates on the reactive edit config", async () => {
    const view = mountView();
    await fireEvent.click(await view.findByRole("button", { name: "common.edit" }));

    expect(view.getByTestId("codex-manifest-value").textContent).toBe(
      JSON.stringify({
        ...sourceGroup.codex_models_manifest_config,
        keep_hidden_auto_modes: false,
      }),
    );

    await fireEvent.click(view.getByRole("button", { name: "enable" }));
    expect(view.getByTestId("codex-manifest-value").textContent).toContain(
      '"enabled":true',
    );

    await fireEvent.click(view.getByRole("button", { name: "select account" }));
    expect(view.getByTestId("codex-manifest-value").textContent).toBe(
      JSON.stringify({
        enabled: true,
        account_ids: [17],
        fallback_to_scheduler: false,
        keep_hidden_auto_modes: false,
      }),
    );
  });

  it.each(['openai', 'composite'])("loads Daybreak preferences and disables Red with Blue for %s", async (platform) => {
    listGroups.mockResolvedValueOnce({
      items: [{ ...sourceGroup, platform, openai_daybreak_blue_enabled: true, openai_daybreak_red_enabled: true }],
      total: 1, page: 1, page_size: 20, pages: 1,
    });
    const view = mountView();
    await fireEvent.click(await view.findByRole('button', { name: 'common.edit' }));
    const blue = view.getByRole('switch', { name: 'Daybreak Blue' });
    const red = view.getByRole('switch', { name: 'Daybreak Red' });
    expect(blue.getAttribute('aria-checked')).toBe('true');
    expect(red.getAttribute('aria-checked')).toBe('true');
    await fireEvent.click(blue);
    expect(red.getAttribute('aria-checked')).toBe('false');
    expect(red.hasAttribute('disabled')).toBe(true);
    await fireEvent.submit(view.container.querySelector('#edit-group-form')!);
    await waitFor(() => expect(updateGroup).toHaveBeenCalledWith(42, expect.objectContaining({
      openai_daybreak_blue_enabled: false, openai_daybreak_red_enabled: false,
    })));
  });

  it('defaults old group responses to off and persists independent Blue and Red choices', async () => {
    const view = mountView();
    await fireEvent.click(await view.findByRole('button', { name: 'common.edit' }));
    const blue = view.getByRole('switch', { name: 'Daybreak Blue' });
    const red = view.getByRole('switch', { name: 'Daybreak Red' });
    expect(blue.getAttribute('aria-checked')).toBe('false');
    expect(red.hasAttribute('disabled')).toBe(true);
    await fireEvent.click(blue);
    expect(red.getAttribute('aria-checked')).toBe('false');
    expect(red.hasAttribute('disabled')).toBe(false);
    await fireEvent.click(red);
    await fireEvent.submit(view.container.querySelector('#edit-group-form')!);
    await waitFor(() => expect(updateGroup).toHaveBeenCalledWith(42, expect.objectContaining({
      openai_daybreak_blue_enabled: true, openai_daybreak_red_enabled: true,
    })));
  });

  it.each(['openai', 'composite'])('creates %s groups with Daybreak disabled and clears choices after changing platform', async (platform) => {
    const view = mountView();
    await fireEvent.click(await view.findByRole('button', { name: 'admin.groups.createGroup' }));
    const platformInput = view.container.querySelector('[data-tour="group-form-platform"]')!;
    await fireEvent.update(platformInput, platform);
    const blue = view.getByRole('switch', { name: 'Daybreak Blue' });
    const red = view.getByRole('switch', { name: 'Daybreak Red' });
    expect(blue.getAttribute('aria-checked')).toBe('false');
    expect(red.getAttribute('aria-checked')).toBe('false');
    await fireEvent.click(blue);
    await fireEvent.click(red);
    await fireEvent.update(platformInput, 'anthropic');
    expect(view.queryByRole('switch', { name: 'Daybreak Blue' })).toBeNull();
    await fireEvent.update(platformInput, platform);
    expect(view.getByRole('switch', { name: 'Daybreak Blue' }).getAttribute('aria-checked')).toBe('false');
    expect(view.getByRole('switch', { name: 'Daybreak Red' }).getAttribute('aria-checked')).toBe('false');
    await fireEvent.update(view.getByPlaceholderText('admin.groups.enterGroupName'), 'New group');
    await fireEvent.submit(view.container.querySelector('#create-group-form')!);
    await waitFor(() => expect(createGroup).toHaveBeenCalledWith(expect.objectContaining({
      platform, openai_daybreak_blue_enabled: false, openai_daybreak_red_enabled: false,
    })));
  });

  it('does not show Daybreak switches for other platforms', async () => {
    listGroups.mockResolvedValueOnce({
      items: [{ ...sourceGroup, platform: 'anthropic' }],
      total: 1, page: 1, page_size: 20, pages: 1,
    });
    const view = mountView();
    await fireEvent.click(await view.findByRole('button', { name: 'common.edit' }));
    expect(view.queryByRole('switch', { name: 'Daybreak Blue' })).toBeNull();
    expect(view.queryByRole('switch', { name: 'Daybreak Red' })).toBeNull();
  });

  it.each([false, true])("keeps total quota isolated from simple mode (%s)", async (simpleMode) => {
    authState.isSimpleMode = simpleMode;
    listGroups.mockResolvedValueOnce({
      items: [{ ...sourceGroup, subscription_type: "total_quota", total_limit_usd: 25 }],
      total: 1,
      page: 1,
      page_size: 20,
      pages: 1,
    });
    const view = mountView();
    await fireEvent.click(await view.findByRole("button", { name: "common.edit" }));

    const totalInput = view.queryByPlaceholderText("admin.groups.subscription.totalLimitPlaceholder");
    expect(totalInput).toBeNull();
    if (simpleMode) {
      expect(totalInput).toBeNull();
      expect(view.queryByTestId("codex-manifest-field")).toBeNull();
    } else {
      expect(view.getByText('subscription.grantAmountHint')).toBeTruthy();
    }

    await fireEvent.submit(view.container.querySelector("#edit-group-form")!);
    await waitFor(() => expect(updateGroup).toHaveBeenCalledTimes(1));
    if (simpleMode) {
      expect(updateGroup).toHaveBeenCalledWith(42, { name: "OpenAI", description: "", i18n: {} });
    } else {
      expect(updateGroup).toHaveBeenCalledWith(42, expect.objectContaining({
        subscription_type: "total_quota",
      }));
      expect(updateGroup.mock.calls[0]![1]).not.toHaveProperty('total_limit_usd');
    }
  });
});
