import { useEffect, useRef, useState, type FormEvent, type RefObject } from 'react'
import { useTranslation } from 'react-i18next'
import { Check, Plus, Settings, Trash2, Zap } from 'lucide-react'
import { create, equals, type JsonObject } from '@bufbuild/protobuf'
import { AgentConfigSchema, ConnectionCheckSchema, DistributeConfigSchema, LLMProbeResultSchema } from '../cyber-proto'
import { getConfigStatus, llmConfigured, saveConfig, testLLM, testConn, listLLMModels } from '../api'
import type { ConfigView, ConnectionCheck, DistributeConfig, LLMProbeResult, ServerStatus } from '../api'
import { Button, Input, Select, SelectTrigger, SelectContent, SelectItem, SelectValue, Badge, Spinner, Callout, Field, Switch, ResultLine } from '@cyber/ui'
import { cn } from '@cyber/theme'
import { ModelCombobox } from './ModelCombobox'
import { ToolDrawer } from './layout/ToolDrawer'

// ConfigFormState is the panel's editable form model (secrets as typed, blank =
// keep the stored value). It converts to the proto DistributeConfig at the API
// boundary — see formToDistributeConfig. Scanner settings use extensions.
interface LLMProfileForm {
  id: string
  name: string
  provider: string
  base_url: string
  api_key: string
  model: string
  proxy: string
  context_window?: number
  max_tokens?: number
  timeout?: number
  images?: boolean
}

interface ConfigFormState {
  llm: { active_profile: string; providers: LLMProfileForm[] }
  cyberhub: { url: string; key: string; mode: string; proxy: string; mitm?: boolean }
  recon: { hunter_api_key: string; proxy: string; limit?: number }
  scan: { verify: string }
  search: { keenable_key: string; tavily_keys: string }
  ioa: { url: string; token: string; space: string }
  agent: NonNullable<DistributeConfig['agent']>
  traffic: DistributeConfig['traffic']
  extensions: DistributeConfig['extensions']
}

function formToDistributeConfig(form: ConfigFormState, original?: ConfigFormState, scanEnabled = false): DistributeConfig {
  // Opening LLM settings must not materialize empty defaults in every other
  // extension. Those apparent graph changes used to cancel active sessions.
  const extensions = { ...form.extensions }
  const editSection = (key: string, values: object, previous: object | undefined, serialized = values) => {
    if (!original || JSON.stringify(values) !== JSON.stringify(previous)) {
      extensions[key] = { ...extensions[key], ...Object.fromEntries(Object.entries(serialized).filter(([, value]) => value !== undefined)) }
    }
  }
  editSection('cyberhub', form.cyberhub, original?.cyberhub)
  editSection('recon', form.recon, original?.recon, { ...form.recon, limit: form.recon.limit ?? 0 })
  if (scanEnabled) editSection('scan', form.scan, original?.scan)
  editSection('search', form.search, original?.search)
  editSection('ioa.client', form.ioa, original?.ioa, {
    url: form.ioa.url, token: form.ioa.token, space: form.ioa.space,
  })
  return create(DistributeConfigSchema, {
    llm: {
      activeProfile: form.llm.active_profile,
      providers: form.llm.providers.map((profile) => ({
        id: profile.id,
        name: profile.name,
        provider: profile.provider,
        baseUrl: profile.base_url,
        apiKey: profile.api_key,
        model: profile.model,
        proxy: profile.proxy,
        maxTokens: profile.max_tokens ?? 0,
        contextWindow: profile.context_window ?? 0,
        timeout: profile.timeout ?? 0,
        images: profile.images,
      })),
    },
    extensions,
    agent: original && equals(AgentConfigSchema, original.agent, form.agent) ? undefined : form.agent,
    traffic: form.traffic,
  })
}

interface ConfigPanelProps {
  open: boolean
  status: ServerStatus | null
  capabilities?: readonly string[]
  initialSection?: 'llm' | 'jev'
  onClose: () => void
  onSaved: () => void
}

type TabKey = 'llm' | 'guardrail' | 'cyberhub' | 'recon' | 'scan' | 'search' | 'ioa' | 'agent'

const TABS: { key: TabKey; labelKey: string }[] = [
  { key: 'llm', labelKey: 'tabLLM' },
  { key: 'guardrail', labelKey: 'tabGuardrail' },
  { key: 'cyberhub', labelKey: 'tabCyberhub' },
  { key: 'recon', labelKey: 'tabRecon' },
  { key: 'scan', labelKey: 'tabScan' },
  { key: 'search', labelKey: 'tabSearch' },
  { key: 'ioa', labelKey: 'tabServer' },
  { key: 'agent', labelKey: 'tabAgent' },
]

type LLMProtocol = 'openai' | 'anthropic'

const LLM_PROVIDER_PRESETS: { value: string; label: string; protocol: LLMProtocol; baseUrl: string }[] = [
  { value: 'openai', label: 'OpenAI', protocol: 'openai', baseUrl: 'https://api.openai.com/v1' },
  { value: 'anthropic', label: 'Anthropic', protocol: 'anthropic', baseUrl: 'https://api.anthropic.com/v1' },
  { value: 'deepseek', label: 'DeepSeek', protocol: 'openai', baseUrl: 'https://api.deepseek.com/v1' },
  { value: 'openrouter', label: 'OpenRouter', protocol: 'openai', baseUrl: 'https://openrouter.ai/api/v1' },
  { value: 'groq', label: 'Groq', protocol: 'openai', baseUrl: 'https://api.groq.com/openai/v1' },
  { value: 'moonshot', label: 'Moonshot', protocol: 'openai', baseUrl: 'https://api.moonshot.cn/v1' },
  { value: 'ollama', label: 'Ollama', protocol: 'openai', baseUrl: 'http://localhost:11434/v1' },
  { value: 'zhipu', label: 'Zhipu GLM', protocol: 'openai', baseUrl: 'https://open.bigmodel.cn/api/paas/v4' },
  { value: 'custom-openai', label: '', protocol: 'openai', baseUrl: '' },
  { value: 'custom-anthropic', label: '', protocol: 'anthropic', baseUrl: '' },
]

function emptyForm(name: string): ConfigFormState {
  const profile = blankLLMProfile('default', name)
  return {
    llm: { active_profile: profile.id, providers: [profile] },
    cyberhub: { url: '', key: '', mode: '', proxy: '' },
    recon: { hunter_api_key: '', proxy: '' },
    scan: { verify: '' },
    search: { keenable_key: '', tavily_keys: '' },
    ioa: { url: '', token: '', space: '' },
    agent: create(AgentConfigSchema),
    traffic: undefined,
    extensions: {},
  }
}

function statusToForm(cs: ConfigView): ConfigFormState {
	const active = cs.llm?.active
	const ioa = cs.extensions['ioa.client']
	const ioaValues = ioa?.values ?? {}
  const cyberhub = cs.extensions.cyberhub?.values ?? {}
  const recon = cs.extensions.recon?.values ?? {}
  const scan = cs.extensions.scan?.values ?? {}
  const profiles: LLMProfileForm[] = cs.llm?.providers.length
    ? cs.llm.providers.map(profile => ({
        id: profile.id,
        name: profile.name,
        provider: profile.provider,
        base_url: profile.baseUrl,
        api_key: '',
        model: profile.model,
        proxy: profile.proxy,
        context_window: positiveInteger(profile.contextWindow),
        max_tokens: positiveInteger(profile.maxTokens),
        timeout: positiveInteger(profile.timeout),
        images: profile.images,
      }))
    : [{
        id: cs.llm?.activeProfile || 'default',
        name: active?.name || active?.model || active?.provider || 'Default',
        provider: active?.provider || '',
        base_url: active?.baseUrl || '',
        api_key: '',
        model: active?.model || '',
        proxy: active?.proxy || '',
        context_window: positiveInteger(active?.contextWindow),
        max_tokens: positiveInteger(active?.maxTokens),
        timeout: positiveInteger(active?.timeout),
        images: active?.images,
      }]
  return {
    llm: {
      active_profile: cs.llm?.activeProfile || profiles[0].id,
      providers: profiles,
    },
    cyberhub: { url: typeof cyberhub.url === 'string' ? cyberhub.url : '', key: '', mode: typeof cyberhub.mode === 'string' ? cyberhub.mode : '', proxy: typeof cyberhub.proxy === 'string' ? cyberhub.proxy : '', mitm: typeof cyberhub.mitm === 'boolean' ? cyberhub.mitm : undefined },
    recon: { hunter_api_key: '', proxy: typeof recon.proxy === 'string' ? recon.proxy : '', limit: positiveInteger(typeof recon.limit === 'number' ? recon.limit : undefined) },
    scan: { verify: typeof scan.verify === 'string' ? scan.verify : '' },
    search: { keenable_key: '', tavily_keys: '' },
    ioa: {
      url: typeof ioaValues.url === 'string' ? ioaValues.url : '',
      token: '',
      space: typeof ioaValues.space === 'string' ? ioaValues.space : '',
    },
    agent: create(AgentConfigSchema, cs.agent ?? {}),
    traffic: cs.traffic,
    extensions: Object.fromEntries(Object.entries(cs.extensions).map(([key, section]) => [key, section.values ?? {}])),
  }
}

function blankLLMProfile(id: string, name: string): LLMProfileForm {
  return { id, name, provider: 'openai', base_url: 'https://api.openai.com/v1', api_key: '', model: '', proxy: '' }
}

function providerPresetValue(profile: LLMProfileForm): string {
  const baseURL = profile.base_url.trim().replace(/\/+$/, '')
  if (!baseURL) return `custom-${profile.provider}`
  return LLM_PROVIDER_PRESETS.find(preset =>
    preset.protocol === profile.provider && preset.baseUrl.replace(/\/+$/, '') === baseURL
  )?.value || `custom-${profile.provider}`
}

function positiveInteger(value: number | undefined): number | undefined {
  return Number.isSafeInteger(value) && Number(value) > 0 ? value : undefined
}

function positiveIntegerFromInput(value: string): number | undefined {
  if (value.trim() === '') return undefined
  return positiveInteger(Number(value))
}

// sectionStatus returns the readiness badges for the active settings section.
// Each tab surfaces ITS OWN dependencies (Recon → FOFA/Hunter, Search → Keenable/Tavily,
// IOA → token) instead of repeating the global "LLM ready" badge on every tab.
// Local-only tabs (scan, agent) have no external dependency, so they return none
// and only the global "config loaded" badge shows.
function sectionStatus(
  tab: TabKey,
  cs: ConfigView | null,
  status: ServerStatus | null,
  t: (key: string) => string,
): { key: string; label: string; ok: boolean }[] {
  const tag = (name: string, ok: boolean) => ({ key: name, label: `${name} ${ok ? t('configured') : t('notConfigured')}`, ok })
  switch (tab) {
    case 'llm':
      const ok = llmConfigured(status)
      return [
        { key: 'llm', label: ok ? t('llmConfigured') : t('llmNotConfigured'), ok },
        ...(cs?.extensions.jev?.configuredSecrets.includes('api_key') ? [tag('JEV', true)] : []),
      ]
    case 'cyberhub':
      return [tag('Cyberhub', !!(cs?.extensions.cyberhub?.values?.url && cs?.extensions.cyberhub?.configuredSecrets.includes('key')))]
    case 'recon':
      return [
        tag('FOFA', !!cs?.extensions.gateway?.configuredSecrets.includes('fofa.key')),
        tag('Hunter', !!cs?.extensions.recon?.configuredSecrets.includes('hunter_api_key')),
      ]
    case 'search':
      return [
        tag('Keenable', !!cs?.extensions.search?.configuredSecrets.includes('keenable_key')),
        tag('Tavily', !!cs?.extensions.search?.configuredSecrets.includes('tavily_keys')),
      ]
    case 'guardrail':
      // The settings view contains stored values; an environment key stays server-side.
      return cs?.extensions.guardrail?.values?.provider === 'jev' && cs.extensions.jev?.configuredSecrets.includes('api_key') ? [tag('JEV', true)] : []
    case 'ioa': {
      const ioa = cs?.extensions['ioa.client']
      return [tag('Server', !!(ioa?.values?.url && ioa.configuredSecrets.includes('token')))]
    }
    default:
      return [] // scan, agent — local only
  }
}

export default function ConfigPanel({ open, status, capabilities = [], initialSection = 'llm', onClose, onSaved }: ConfigPanelProps) {
  const { t } = useTranslation('config')
  const [cs, setCs] = useState<ConfigView | null>(null)
  const [form, setForm] = useState<ConfigFormState>(() => emptyForm(t('newProfileName')))
  const [loading, setLoading] = useState(false)
  const [saving, setSaving] = useState(false)
  const [error, setError] = useState('')
  const [activeTab, setActiveTab] = useState<TabKey>('llm')
  const [selectedLLMProfileID, setSelectedLLMProfileID] = useState('default')
  const [invalidModelProfileID, setInvalidModelProfileID] = useState('')
  const jevInputRef = useRef<HTMLInputElement>(null)
  const [focusJEV, setFocusJEV] = useState(false)
  const scanEnabled = capabilities.includes('scan')

  useEffect(() => {
    if (!open) return
    setActiveTab('llm')
    setFocusJEV(initialSection === 'jev')
    setLoading(true)
    setError('')
    setInvalidModelProfileID('')
    getConfigStatus()
      .then((s) => {
        const next = statusToForm(s)
        setCs(s)
        setForm(next)
        setSelectedLLMProfileID(next.llm.active_profile)
      })
      .catch((err: Error) => setError(err.message || t('failedLoad')))
      .finally(() => setLoading(false))
  }, [open, initialSection])

  useEffect(() => {
    if (!open || loading || activeTab !== 'llm' || !focusJEV || !jevInputRef.current) return
    jevInputRef.current.focus()
    jevInputRef.current.scrollIntoView({ block: 'center' })
    setFocusJEV(false)
  }, [open, loading, activeTab, focusJEV])

  const handleSave = async (event: FormEvent) => {
    event.preventDefault()

    const invalidProfile = form.llm.providers.find(profile => !profile.model.trim())
    if (invalidProfile) {
      setActiveTab('llm')
      setSelectedLLMProfileID(invalidProfile.id)
      setInvalidModelProfileID(invalidProfile.id)
      setError(t('modelRequiredProfile', { name: invalidProfile.name || invalidProfile.id || t('unnamedProfile') }))
      return
    }

    setSaving(true)
    setError('')
    try {
      await saveConfig(formToDistributeConfig(form, cs ? statusToForm(cs) : undefined, scanEnabled))
      onSaved()
      onClose()
    } catch (err: unknown) {
      const message = err instanceof Error ? err.message : String(err)
      setError(message || t('failedSave'))
    } finally {
      setSaving(false)
    }
  }

  return (
    <ToolDrawer
      open={open}
      onClose={onClose}
      icon={Settings}
      title={t('settings')}
      description={cs?.path || status?.configPath || 'cyber.yaml'}
      contentProps={{ onInteractOutside: (event) => event.preventDefault() }}
    >
      <form onSubmit={handleSave} className="flex h-full min-h-0 w-full flex-col">
        <div className="flex shrink-0 gap-1 overflow-x-auto border-b border-border px-4 py-1">
          {TABS.filter(tab => (tab.key === 'llm' || tab.key === 'agent' || !!cs?.extensions[tab.key === 'ioa' ? 'ioa.client' : tab.key]) && (tab.key !== 'scan' || scanEnabled)).map((tab) => (
            <Button
              key={tab.key} type="button" variant="ghost" size="sm"
              active={activeTab === tab.key} onClick={() => setActiveTab(tab.key)}
              className={cn('h-8 text-xs', activeTab !== tab.key && 'text-muted-foreground')}
            >{t(tab.labelKey)}</Button>
          ))}
        </div>

        <div className="min-h-0 flex-1 overflow-y-auto p-4">
          {loading ? (
            <div className="flex h-48 flex-col items-center justify-center gap-3 text-muted-foreground">
              <Spinner className="h-8 w-8" />
              <span className="text-xs">{t('loading')}</span>
            </div>
          ) : (
            <>
              <Callout className="mb-3">{t('configurationLayersHint')}</Callout>
              <div className="mb-3 flex flex-wrap items-center gap-2 text-xs">
                {sectionStatus(activeTab, cs, status, t).map((b) => (
                  <Badge key={b.key} variant={b.ok ? 'success' : 'warning'} className="text-xs">{b.label}</Badge>
                ))}
                <Badge variant={cs?.loaded ? 'success' : 'warning'} className="text-xs">{cs?.loaded ? t('configLoaded') : t('configFromFlags')}</Badge>
              </div>
              <div className="min-h-[12rem]">
                {activeTab === 'llm' && (
                  <LLMTab
                    jevInputRef={jevInputRef}
                    form={form}
                    setForm={setForm}
                    cs={cs}
                    selectedProfileID={selectedLLMProfileID}
                    onSelectProfile={setSelectedLLMProfileID}
                    invalidModelProfileID={invalidModelProfileID}
                    onInvalidModel={(profile) => {
                      setInvalidModelProfileID(profile.id)
                      setError(t('modelRequiredProfile', { name: profile.name || profile.id || t('unnamedProfile') }))
                    }}
                    onModelChange={(profileID) => {
                      if (invalidModelProfileID === profileID) {
                        setInvalidModelProfileID('')
                        setError('')
                      }
                    }}
                  />
                )}
                {activeTab === 'cyberhub' && <CyberhubTab form={form} setForm={setForm} cs={cs} />}
                {activeTab === 'guardrail' && <GuardrailTab form={form} setForm={setForm} onConfigureJEV={() => {
                  setActiveTab('llm')
                  setFocusJEV(true)
                }} />}
                {activeTab === 'recon' && <ReconTab form={form} setForm={setForm} cs={cs} />}
                {activeTab === 'scan' && <ScanTab form={form} setForm={setForm} />}
                {activeTab === 'search' && <SearchTab form={form} setForm={setForm} cs={cs} />}
                {activeTab === 'ioa' && <IOATab form={form} setForm={setForm} cs={cs} />}
                {activeTab === 'agent' && <AgentTab form={form} setForm={setForm} />}
              </div>
            </>
          )}

          {error && <Callout tone="destructive" className="mt-3">{error}</Callout>}
        </div>

        <div className="flex shrink-0 flex-row justify-end gap-2 border-t border-border/60 px-4 py-3">
          <Button type="button" variant="outline" onClick={onClose}>{t('close')}</Button>
          <Button type="submit" disabled={loading || saving}>{saving && <Spinner className="h-4 w-4" />}{t('save')}</Button>
        </div>
      </form>
    </ToolDrawer>
  )
}

type TabProps = { form: ConfigFormState; setForm: React.Dispatch<React.SetStateAction<ConfigFormState>>; cs?: ConfigView | null }

function LLMTab({
  jevInputRef,
  form,
  setForm,
  cs,
  selectedProfileID,
  onSelectProfile,
  invalidModelProfileID,
  onInvalidModel,
  onModelChange,
}: TabProps & {
  jevInputRef: RefObject<HTMLInputElement>
  selectedProfileID: string
  onSelectProfile: (id: string) => void
  invalidModelProfileID: string
  onInvalidModel: (profile: LLMProfileForm) => void
  onModelChange: (profileID: string) => void
}) {
  const { t } = useTranslation('config')
  const [testing, setTesting] = useState(false)
  const [result, setResult] = useState<LLMProbeResult | null>(null)
  const [models, setModels] = useState<string[]>([])
  const [fetchingModels, setFetchingModels] = useState(false)
  const [modelsError, setModelsError] = useState<string | null>(null)
  const [modelsNotice, setModelsNotice] = useState<string | null>(null)

  const profiles = form.llm.providers
  const profile = profiles.find(item => item.id === selectedProfileID) || profiles[0]
  const configuredProfile = cs?.llm?.providers.find(item => item.id === profile?.id)

  const patchProfile = (patch: Partial<LLMProfileForm>) => {
    if (!profile) return
    setForm(current => ({
      ...current,
      llm: {
        ...current.llm,
        providers: current.llm.providers.map(item => item.id === profile.id ? { ...item, ...patch } : item),
      },
    }))
  }

  const updateProfile = <K extends keyof LLMProfileForm,>(key: K, value: LLMProfileForm[K]) => {
    patchProfile({ [key]: value } as Partial<LLMProfileForm>)
  }

  const resetProviderState = () => {
    setModels([])
    setModelsError(null)
    setModelsNotice(null)
    setResult(null)
  }

  const selectProviderPreset = (value: string) => {
    const selected = LLM_PROVIDER_PRESETS.find(item => item.value === value)
    if (!selected) return
    patchProfile({ provider: selected.protocol, base_url: selected.baseUrl })
    resetProviderState()
  }

  const addProfile = () => {
    const next = blankLLMProfile(`llm-${Date.now()}`, t('newProfileName'))
    setForm(current => ({ ...current, llm: { ...current.llm, providers: [...current.llm.providers, next] } }))
    onSelectProfile(next.id)
    setModels([])
    setModelsError(null)
    setModelsNotice(null)
    setResult(null)
  }

  const removeProfile = () => {
    if (!profile || profiles.length <= 1) return
    const remaining = profiles.filter(item => item.id !== profile.id)
    const nextActive = form.llm.active_profile === profile.id ? remaining[0].id : form.llm.active_profile
    setForm(current => ({
      ...current,
      llm: { ...current.llm, active_profile: nextActive, providers: remaining },
    }))
    onSelectProfile(remaining[0].id)
    setModels([])
    setModelsError(null)
    setModelsNotice(null)
    setResult(null)
  }

  const setActiveProfile = () => {
    if (!profile) return
    if (!profile.model.trim()) {
      onInvalidModel(profile)
      return
    }
    setForm(current => ({ ...current, llm: { ...current.llm, active_profile: profile.id } }))
  }

  const handleFetchModels = async () => {
    if (!profile) return
    setFetchingModels(true)
    setModelsError(null)
    setModelsNotice(null)
    try {
      const res = await listLLMModels({
        profileId: profile.id,
        provider: profile.provider,
        baseUrl: profile.base_url,
        apiKey: profile.api_key,
        proxy: profile.proxy,
      })
      if (res.ok) {
        setModels(res.models ?? [])
        if (!res.supported) setModelsNotice(t('modelsUnsupported'))
        else if ((res.models ?? []).length === 0) setModelsNotice(t('modelsEmpty'))
      } else {
        setModelsError(res.error || t('modelsFailed'))
      }
    } catch (err: unknown) {
      const message = err instanceof Error ? err.message : String(err)
      setModelsError(message || t('modelsFailed'))
    } finally {
      setFetchingModels(false)
    }
  }

  const handleTest = async () => {
    if (!profile) return
    setTesting(true)
    setResult(null)
    try {
      const res = await testLLM({
        profileId: profile.id,
        provider: profile.provider,
        baseUrl: profile.base_url,
        apiKey: profile.api_key,
        model: profile.model,
        proxy: profile.proxy,
      })
      setResult(res)
    } catch (err: unknown) {
      const message = err instanceof Error ? err.message : String(err)
      setResult(create(LLMProbeResultSchema, { ok: false, provider: profile.provider, model: profile.model, error: message || t('testFailed') }))
    } finally {
      setTesting(false)
    }
  }

  if (!profile) return null

  const modelRequired = invalidModelProfileID === profile.id && !profile.model.trim()
  const lowContextWindow = profile.context_window !== undefined && profile.context_window < 8192

  return (
    <div className="grid gap-3 sm:grid-cols-2">
      <div className="sm:col-span-2 flex flex-wrap items-center gap-2 rounded-lg border border-border/70 bg-muted/15 p-2">
        {profiles.map(item => {
          const active = item.id === form.llm.active_profile
          const selected = item.id === profile.id
          return (
            <button key={item.id} type="button" onClick={() => { onSelectProfile(item.id); setModels([]); setModelsError(null); setModelsNotice(null); setResult(null) }}>
              <Badge
                variant={active ? 'success' : selected ? 'secondary' : 'outline'}
                className={cn('gap-1.5 py-1 text-xs transition-colors', selected && 'ring-2 ring-primary/15')}
              >
                {active && <Check className="h-3 w-3" />}
                {item.name || item.model || item.provider || t('unnamedProfile')}
              </Badge>
            </button>
          )
        })}
        <Button type="button" variant="ghost" size="xs" onClick={addProfile} className="gap-1 text-muted-foreground">
          <Plus className="h-3.5 w-3.5" />
          {t('addLLMProfile')}
        </Button>
      </div>

      <Field label={t('profileName')}>
        <Input value={profile.name} onChange={(e) => updateProfile('name', e.target.value)} placeholder={t('profileNameHint')} />
      </Field>
      <Field label={t('provider')} hint={t('providerPresetHint')}>
        <Select value={providerPresetValue(profile)} onValueChange={selectProviderPreset}>
          <SelectTrigger className="h-9 w-full"><SelectValue placeholder={t('selectProvider')} /></SelectTrigger>
          <SelectContent>
            {LLM_PROVIDER_PRESETS.map((preset) => (
              <SelectItem key={preset.value} value={preset.value}>
                {preset.label || t(preset.protocol === 'openai' ? 'customOpenAI' : 'customAnthropic')} · {preset.protocol}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
      </Field>
      <Field label={t('model')} error={modelRequired ? t('modelRequired') : modelsError} hint={modelsNotice}>
        <ModelCombobox
          value={profile.model}
          onChange={(v) => {
            updateProfile('model', v)
            if (v.trim()) onModelChange(profile.id)
          }}
          models={models}
          loading={fetchingModels}
          error={modelsError}
          onRefresh={handleFetchModels}
          placeholder="deepseek-v4-pro / gpt-4.1"
        />
      </Field>
      <Field label={t('baseUrl')}><Input value={profile.base_url} onChange={(e) => updateProfile('base_url', e.target.value)} placeholder={t('providerDefault')} /></Field>
      <Field
        label={t('contextWindow')}
        hint={lowContextWindow
          ? <span role="status" className="text-destructive">{t('contextWindowLow')}</span>
          : t('contextWindowAuto')}
      >
        <Input
          type="number"
          min={1}
          step={1}
          value={profile.context_window ?? ''}
          onChange={(e) => updateProfile('context_window', positiveIntegerFromInput(e.target.value))}
          placeholder={t('contextWindowAuto')}
        />
      </Field>
      <Field label={t('maxTokens')}>
        <Input
          type="number"
          min={1}
          step={1}
          value={profile.max_tokens ?? ''}
          onChange={(e) => updateProfile('max_tokens', positiveIntegerFromInput(e.target.value))}
          placeholder={t('modelDefault')}
        />
      </Field>
      <Field label={t('llmTimeout')}>
        <Input
          type="number"
          min={1}
          step={1}
          value={profile.timeout ?? ''}
          onChange={(e) => updateProfile('timeout', positiveIntegerFromInput(e.target.value))}
          placeholder={t('providerDefault')}
        />
      </Field>
      <Field label={t('proxy')}><Input value={profile.proxy} onChange={(e) => updateProfile('proxy', e.target.value)} placeholder="http://127.0.0.1:7890" /></Field>
      <div className="sm:col-span-2">
        <label className="flex items-center gap-2 text-xs text-muted-foreground">
          <Switch checked={profile.images ?? false} onCheckedChange={(value) => updateProfile('images', value)} />
          {t('imageInput')}
        </label>
      </div>
      <div className="sm:col-span-2">
        <Field label={t('apiKey')}>
          <Input type="password" value={profile.api_key} onChange={(e) => updateProfile('api_key', e.target.value)}
            placeholder={configuredProfile?.apiKeyConfigured ? t('configuredKeep') : t('apiKeyRequired')} />
        </Field>
      </div>
      {cs?.extensions.jev && <div className="sm:col-span-2">
        <Field label={t('jevApiKey')} hint={t('jevKeyInLLMHint')}>
          <Input
            ref={jevInputRef}
            aria-label={t('jevApiKey')}
            type="password"
            autoComplete="new-password"
            value={typeof form.extensions.jev?.api_key === 'string' ? form.extensions.jev.api_key : ''}
            onChange={(e) => setForm(current => ({
              ...current,
              extensions: { ...current.extensions, jev: { ...current.extensions.jev, api_key: e.target.value } },
            }))}
            placeholder={cs?.extensions.jev?.configuredSecrets.includes('api_key') ? t('configuredKeep') : 'TYPESAFE_API_KEY'}
          />
        </Field>
      </div>}
      <div className="sm:col-span-2 flex flex-wrap items-center gap-3">
        <Button type="button" variant="outline" size="sm" onClick={handleTest} disabled={testing || !profile.model.trim()}>
          {testing ? <ProbePulse /> : <Zap className="h-4 w-4" />}
          {testing ? t('testing') : t('testConnection')}
        </Button>
        {profile.id !== form.llm.active_profile && (
          <Button type="button" variant="outline" size="sm" onClick={setActiveProfile}>
            <Check className="h-4 w-4" />
            {t('setActiveProfile')}
          </Button>
        )}
        {profiles.length > 1 && (
          <Button type="button" variant="ghost" size="sm" onClick={removeProfile} className="text-destructive hover:text-destructive">
            <Trash2 className="h-4 w-4" />
            {t('removeProfile')}
          </Button>
        )}
        {result && (
          <ResultLine ok={result.ok} title={result.ok ? undefined : result.error}>
            {result.ok
              ? <>{t('testOk')} · {t('testLatency')} {String(result.latencyMs)}ms{result.reply ? ` · ${t('testReply')}: ${result.reply}` : ''}</>
              : <>{t('testFailed')}: {result.error}</>}
          </ResultLine>
        )}
      </div>
    </div>
  )
}

function CyberhubTab({ form, setForm, cs }: TabProps) {
  const { t } = useTranslation('config')
  const u = (k: string, v: string) => setForm((f) => ({ ...f, cyberhub: { ...f.cyberhub, [k]: v } }))
  return (
    <div className="grid gap-3 sm:grid-cols-2">
      <Field label={t('cyberhubUrl')}><Input value={form.cyberhub.url} onChange={(e) => u('url', e.target.value)} placeholder="https://cyberhub.example.com" /></Field>
      <Field label={t('mode')}>
        <Select value={form.cyberhub.mode || 'merge'} onValueChange={(v) => u('mode', v)}>
          <SelectTrigger className="h-9 w-full"><SelectValue placeholder="merge" /></SelectTrigger>
          <SelectContent><SelectItem value="merge">merge</SelectItem><SelectItem value="override">override</SelectItem></SelectContent>
        </Select>
      </Field>
      <Field label={t('proxy')}><Input value={form.cyberhub.proxy} onChange={(e) => u('proxy', e.target.value)} placeholder="socks5://127.0.0.1:1080" /></Field>
      <Field label={t('apiKey')}>
        <Input type="password" value={form.cyberhub.key} onChange={(e) => u('key', e.target.value)}
		  placeholder={cs?.extensions.cyberhub?.configuredSecrets.includes('key') ? t('configuredKeep') : t('cyberhubApiKey')} />
      </Field>
      <ConnTest section="cyberhub" form={form} />
    </div>
  )
}

function ReconTab({ form, setForm, cs }: TabProps) {
  const { t } = useTranslation('config')
  const u = (k: string, v: string) => setForm((f) => ({ ...f, recon: { ...f.recon, [k]: v } }))
  const fofa = (form.extensions.gateway?.fofa ?? {}) as JsonObject
  const updateFofa = (key: string, value: string) => setForm(f => ({ ...f, extensions: {
    ...f.extensions, gateway: { ...f.extensions.gateway, fofa: { ...fofa, [key]: value } },
  } }))
  return (
    <div className="grid gap-3 sm:grid-cols-2">
      {cs?.extensions.gateway && <>
        <Field label={t('fofaKey')}><Input type="password" value={typeof fofa.key === 'string' ? fofa.key : ''} onChange={(e) => updateFofa('key', e.target.value)} placeholder={cs.extensions.gateway.configuredSecrets.includes('fofa.key') ? t('configuredKeep') : t('fofaApiKey')} /></Field>
        <Field label={`FOFA ${t('baseUrl')}`}><Input value={typeof fofa.base_url === 'string' ? fofa.base_url : ''} onChange={(e) => updateFofa('base_url', e.target.value)} placeholder="https://fofa.info" /></Field>
      </>}
      <Field label={t('hunterApiKey')}><Input type="password" value={form.recon.hunter_api_key} onChange={(e) => u('hunter_api_key', e.target.value)} placeholder={cs?.extensions.recon?.configuredSecrets.includes('hunter_api_key') ? t('configuredKeep') : t('hex64')} /></Field>
      <Field label={t('reconProxy')}><Input value={form.recon.proxy} onChange={(e) => u('proxy', e.target.value)} placeholder="socks5://host:port" /></Field>
      <Field label={t('perQueryLimit')}>
        <Input type="number" value={form.recon.limit ?? ''} onChange={(e) => { const v = e.target.value; setForm((f) => ({ ...f, recon: { ...f.recon, limit: v === '' ? undefined : parseInt(v, 10) } })) }} placeholder={t('unlimited')} />
      </Field>
      <ConnTest section="recon" form={form} />
      {cs?.extensions.gateway && <ConnTest section="gateway.fofa" form={form} label="FOFA" />}
    </div>
  )
}

function ScanTab({ form, setForm }: Omit<TabProps, 'cs'>) {
  const { t } = useTranslation('config')
  return (
    <div className="grid gap-3 sm:grid-cols-2">
      <Field label={t('defaultVerifyMode')}>
        <Select value={form.scan.verify || 'default'} onValueChange={(v) => setForm((f) => ({ ...f, scan: { ...f.scan, verify: v === 'default' ? '' : v } }))}>
          <SelectTrigger className="h-9 w-full"><SelectValue /></SelectTrigger>
          <SelectContent>{['default','on','off'].map((v) => <SelectItem key={v} value={v}>{t(`verify_${v}`)}</SelectItem>)}</SelectContent>
        </Select>
      </Field>
      <p className="sm:col-span-2 text-xs text-muted-foreground">{t('localOnlyNote')}</p>
    </div>
  )
}

function SearchTab({ form, setForm, cs }: TabProps) {
  const { t } = useTranslation('config')
  return (
    <div className="grid gap-3">
      <Field label={t('keenableKey')}>
        <Input type="password" value={form.search.keenable_key} onChange={(e) => setForm((f) => ({ ...f, search: { ...f.search, keenable_key: e.target.value } }))}
          placeholder={cs?.extensions.search?.configuredSecrets.includes('keenable_key') ? t('configuredKeep') : t('keenableHint')} />
      </Field>
      <Field label={t('tavilyKeys')}>
        <Input type="password" value={form.search.tavily_keys} onChange={(e) => setForm((f) => ({ ...f, search: { ...f.search, tavily_keys: e.target.value } }))}
          placeholder={cs?.extensions.search?.configuredSecrets.includes('tavily_keys') ? t('configuredKeep') : t('tavilyHint')} />
      </Field>
      <ConnTest section="search" form={form} />
    </div>
  )
}

function IOATab({ form, setForm, cs }: TabProps) {
  const { t } = useTranslation('config')
  const u = (k: string, v: string) => setForm((f) => ({ ...f, ioa: { ...f.ioa, [k]: v } }))
  return (
    <div className="grid gap-3 sm:grid-cols-2">
      <Field label={t('ioaServerUrl')}><Input value={form.ioa.url} onChange={(e) => u('url', e.target.value)} placeholder="http://host:port" /></Field>
      <Field label={t('accessToken')}><Input type="password" value={form.ioa.token} onChange={(e) => u('token', e.target.value)} placeholder={cs?.extensions['ioa.client']?.configuredSecrets.includes('token') ? t('configuredKeep') : t('ioaAccessKey')} /></Field>
      <Field label={t('space')}><Input value={form.ioa.space} onChange={(e) => u('space', e.target.value)} placeholder="default" /></Field>
		<ConnTest section="ioa.client" form={form} />
    </div>
  )
}

function GuardrailTab({ form, setForm, onConfigureJEV }: TabProps & { onConfigureJEV: () => void }) {
  const { t } = useTranslation('config')
  const jev = form.extensions.jev ?? {}
  const policy = form.extensions.guardrail ?? {}
  const update = (key: string, value: string | boolean) => setForm(f => ({
    ...f, extensions: { ...f.extensions, jev: { ...f.extensions.jev, [key]: value } },
  }))
  const value = (key: string, fallback = '') => typeof jev[key] === 'string' ? jev[key] as string : fallback
  const policyValue = (key: string, fallback: string) => typeof policy[key] === 'string' ? policy[key] as string : fallback
  const updatePolicy = (key: string, value: string) => setForm(f => ({
    ...f, extensions: { ...f.extensions, guardrail: { ...f.extensions.guardrail, [key]: value } },
  }))
  return (
    <div className="grid gap-3 sm:grid-cols-2">
      <Callout className="sm:col-span-2">{t('guardrailReloadHint')}</Callout>
      <Field label={t('guardrailEnabled')}>
        <Switch checked={form.extensions.guardrail?.provider === 'jev'} onCheckedChange={enabled => {
          setForm(f => ({ ...f, extensions: { ...f.extensions, guardrail: { ...f.extensions.guardrail, provider: enabled ? 'jev' : 'none' } } }))
        }} />
      </Field>
      <div className="sm:col-span-2">
        <Button type="button" variant="outline" size="sm" onClick={onConfigureJEV}>
          <Settings className="h-4 w-4" />{t('configureJEV')}
        </Button>
      </div>
      <Field label={t('guardrailMode')}>
        <Select value={form.extensions.guardrail?.mode === 'safe' ? 'safe' : 'auto'} onValueChange={mode => {
          setForm(f => ({ ...f, extensions: { ...f.extensions, guardrail: { ...f.extensions.guardrail, mode } } }))
        }}>
          <SelectTrigger aria-label={t('guardrailMode')} className="h-9 w-full"><SelectValue /></SelectTrigger>
          <SelectContent>{['auto', 'safe'].map(mode => <SelectItem key={mode} value={mode}>{t('guardrailMode_' + mode)}</SelectItem>)}</SelectContent>
        </Select>
      </Field>
      <p className="self-center text-xs text-muted-foreground">{t('guardrailModeHint_' + (form.extensions.guardrail?.mode === 'safe' ? 'safe' : 'auto'))}</p>
      <Field label={t('guardrailLevel')}>
        <Select value={policyValue('level', 'standard')} onValueChange={v => updatePolicy('level', v)}>
          <SelectTrigger className="h-9 w-full"><SelectValue /></SelectTrigger>
          <SelectContent>{['permissive', 'standard', 'strict'].map(v => <SelectItem key={v} value={v}>{t('guardrailLevel_' + v)}</SelectItem>)}</SelectContent>
        </Select>
      </Field>
      <Field label={t('guardrailOnError')}>
        <Select value={policyValue('on_error', 'block')} onValueChange={v => updatePolicy('on_error', v)}>
          <SelectTrigger className="h-9 w-full"><SelectValue /></SelectTrigger>
          <SelectContent>{['block', 'review'].map(v => <SelectItem key={v} value={v}>{t('guardrailAction_' + v)}</SelectItem>)}</SelectContent>
        </Select>
      </Field>
      <Field label={t('guardrailModel')}><Input value={value('model', 'jev-1.13.0')} onChange={e => update('model', e.target.value)} /></Field>
      <Field label={t('guardrailTimeout')}><Input value={value('timeout', '10s')} onChange={e => update('timeout', e.target.value)} placeholder="10s" /></Field>
      <Field label={t('guardrailReviewTimeout')}>
        <Input value={String(form.extensions.guardrail?.review_timeout ?? '5m')} placeholder="5m" onChange={e => {
          const timeout = e.target.value
          setForm(f => ({ ...f, extensions: { ...f.extensions, guardrail: { ...f.extensions.guardrail, review_timeout: timeout } } }))
        }} />
      </Field>
      <p className="sm:col-span-2 text-xs text-muted-foreground">{t('guardrailTestHint')}</p>
      <ConnTest section="jev" form={form} />
    </div>
  )
}

function AgentTab({ form, setForm }: Omit<TabProps, 'cs'>) {
  const { t } = useTranslation('config')
  return (
    <div className="grid gap-3 sm:grid-cols-2">
      <Field label={t('timeout')}>
        <Input type="number" value={form.agent.timeout ?? ''} onChange={(e) => setForm((f) => ({ ...f, agent: { ...f.agent, timeout: e.target.value === '' ? undefined : Number(e.target.value) } }))} placeholder="3600" />
      </Field>
      <Field label={t('optionalTools')}>
        <Input value={(form.agent.tools || []).join(', ')} onChange={(e) => { const tools = e.target.value.split(',').map((s) => s.trim()).filter(Boolean); setForm((f) => ({ ...f, agent: { ...f.agent, tools } })) }} placeholder="search, browser" />
      </Field>
      <p className="sm:col-span-2 text-xs text-muted-foreground">{t('localOnlyNote')}</p>
    </div>
  )
}

// ProbePulse — the indicator shown while a connection test is in flight. A radar
// "ping": concentric signal rings emanate from a luminous source dot, echoing the
// deck's radar/sonar motion signature. Deliberately NOT a rotating ring — probing
// a remote endpoint reads as a pulse outward, not a spinner. Under reduced-motion
// the rings hold static, settling into a quiet reticle.
function ProbePulse({ className }: { className?: string }) {
  return (
    <span
      role="status"
      aria-label="probing"
      className={cn('relative inline-flex h-4 w-4 shrink-0 items-center justify-center', className)}
    >
      <span className="absolute h-2.5 w-2.5 rounded-full border border-primary/60 motion-safe:animate-ping" />
      <span className="absolute h-2.5 w-2.5 rounded-full border border-primary/40 motion-safe:animate-ping [animation-delay:0.5s]" />
      <span className="h-1.5 w-1.5 rounded-full bg-primary shadow-[0_0_6px_hsl(var(--primary)_/_0.9)]" />
    </span>
  )
}

// ConnTest renders a "Test connection" button for a settings section and shows
// one result row per external dependency probed.
// The whole form is sent so unsaved edits are tested; blank secrets fall back to
// the stored values on the server.
function ConnTest({ section, form, label }: { section: string; form: ConfigFormState; label?: string }) {
  const { t } = useTranslation('config')
  const [testing, setTesting] = useState(false)
  const [checks, setChecks] = useState<ConnectionCheck[] | null>(null)

  const handleTest = async () => {
    setTesting(true)
    setChecks(null)
    try {
      const res = await testConn(section, formToDistributeConfig(form))
      setChecks(res.checks)
    } catch (err: unknown) {
      const message = err instanceof Error ? err.message : String(err)
      setChecks([create(ConnectionCheckSchema, { name: section, ok: false, error: message || t('testFailed') })])
    } finally {
      setTesting(false)
    }
  }

  return (
    <div className="sm:col-span-2 space-y-2">
      <Button type="button" variant="outline" size="sm" onClick={handleTest} disabled={testing}>
        {testing ? <ProbePulse /> : <Zap className="h-4 w-4" />}
        {label && `${label} · `}{testing ? t('testing') : t('testConnection')}
      </Button>
      {checks && (
        <div className="space-y-1">
          {checks.map((c, i) => <ConnCheckRow key={`${c.name}-${i}`} check={c} />)}
        </div>
      )}
    </div>
  )
}

const CHECK_LABELS: Record<string, string> = {
  fofa: 'FOFA', hunter: 'Hunter', cyberhub: 'Cyberhub', keenable: 'Keenable', tavily: 'Tavily', ioa: 'Server', jev: 'JEV',
}

function ConnCheckRow({ check }: { check: ConnectionCheck }) {
  const { t } = useTranslation('config')
  const label = CHECK_LABELS[check.name] ?? check.name
  return (
    <ResultLine ok={check.ok} title={check.ok ? undefined : check.error}>
      {check.ok
        ? <>{label} · {t('testOk')} · {t('testLatency')} {String(check.latencyMs)}ms{check.detail ? ` · ${check.detail}` : ''}</>
        : <>{label} · {t('testFailed')}: {check.error}</>}
    </ResultLine>
  )
}
