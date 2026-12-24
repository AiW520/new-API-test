import { zodResolver } from '@hookform/resolvers/zod'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { useState } from 'react'
import { useForm, useWatch } from 'react-hook-form'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'
import { z } from 'zod'

import { ConfirmDialog } from '@/components/confirm-dialog'
import { EmptyState } from '@/components/empty-state'
import { ErrorState } from '@/components/error-state'
import { LoadingState } from '@/components/loading-state'
import { MultiSelect } from '@/components/multi-select'
import { Button } from '@/components/ui/button'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { ComboboxInput } from '@/components/ui/combobox-input'
import { Input } from '@/components/ui/input'
import { Switch } from '@/components/ui/switch'
import { Textarea } from '@/components/ui/textarea'
import { api } from '@/lib/api'
import { handleServerError } from '@/lib/handle-server-error'
import {
  getServerErrorStatus,
  requireServerSuccess,
} from '@/lib/server-error-message'

import { SettingsSection } from '../components/settings-section'

type ModelOrchestration = {
  id: number
  version?: number
  public_model: string
  primary_model: string
  description?: string
  enabled: boolean
  allowed_groups?: string[]
  image_model?: string
  image_fallback_models?: string[]
  image_enabled: boolean
  image_edit_enabled: boolean
  max_tool_rounds: number
  max_tool_calls: number
  max_images: number
  timeout_seconds: number
}

type OrchestrationResponse = {
  success: boolean
  message?: string
  data: ModelOrchestration[]
}
type ModelOptionsResponse = {
  success: boolean
  data?: Array<string | { id: string }>
}
type GroupsResponse = {
  success: boolean
  data?: string[] | Record<string, unknown>
}

const orchestrationSchema = z.object({
  id: z.number().int().positive().optional(),
  version: z.number().int().positive().optional(),
  public_model: z.string(),
  primary_model: z.string(),
  description: z.string().optional(),
  enabled: z.boolean(),
  allowed_groups: z.array(z.string()).optional(),
  image_model: z.string().optional(),
  image_fallback_models: z.array(z.string()).optional(),
  image_enabled: z.boolean(),
  image_edit_enabled: z.boolean(),
  max_tool_rounds: z.number().int().min(1).max(16),
  max_tool_calls: z.number().int().min(1).max(32),
  max_images: z.number().int().min(1).max(32),
  timeout_seconds: z.number().int().min(1).max(600),
})
type OrchestrationForm = z.infer<typeof orchestrationSchema>

const emptyForm: OrchestrationForm = {
  public_model: '',
  primary_model: '',
  description: '',
  enabled: false,
  allowed_groups: [],
  image_model: '',
  image_fallback_models: [],
  image_enabled: false,
  image_edit_enabled: false,
  max_tool_rounds: 4,
  max_tool_calls: 8,
  max_images: 8,
  timeout_seconds: 300,
}

async function getOrchestrations() {
  const response = await api.get<OrchestrationResponse>('/api/orchestrations')
  requireServerSuccess(response.data)
  return response.data.data ?? []
}

async function saveOrchestration(form: OrchestrationForm) {
  const path = form.id
    ? `/api/orchestrations/${form.id}`
    : '/api/orchestrations'
  const response = form.id
    ? await api.put<OrchestrationResponse>(path, form)
    : await api.post<OrchestrationResponse>(path, form)
  requireServerSuccess(response.data)
}

export function OrchestrationSettings() {
  const { t } = useTranslation()
  const queryClient = useQueryClient()
  const formMethods = useForm<OrchestrationForm>({
    defaultValues: emptyForm,
    resolver: zodResolver(orchestrationSchema),
  })
  const form = { ...emptyForm, ...useWatch({ control: formMethods.control }) }
  const setForm = formMethods.reset
  const [deleteTarget, setDeleteTarget] = useState<ModelOrchestration | null>(
    null
  )
  const query = useQuery({
    queryKey: ['model-orchestrations'],
    queryFn: getOrchestrations,
  })
  const modelsQuery = useQuery({
    queryKey: ['orchestration-enabled-models'],
    queryFn: async () => {
      const response = await api.get<ModelOptionsResponse>(
        '/api/channel/models_enabled'
      )
      requireServerSuccess(response.data)
      return (response.data.data ?? []).map((item) =>
        typeof item === 'string' ? item : item.id
      )
    },
  })
  const groupsQuery = useQuery({
    queryKey: ['orchestration-groups'],
    queryFn: async () => {
      const response = await api.get<GroupsResponse>('/api/group/')
      requireServerSuccess(response.data)
      const groups = response.data.data ?? []
      return (Array.isArray(groups) ? groups : Object.keys(groups)).filter(
        (group) => group !== 'auto'
      )
    },
  })
  const save = useMutation({
    mutationFn: saveOrchestration,
    onSuccess: async () => {
      await queryClient.invalidateQueries({
        queryKey: ['model-orchestrations'],
      })
      setForm(emptyForm)
      toast.success(t('Model orchestration saved'))
    },
    onError: (error) => {
      handleServerError(error, t('Failed to save model orchestration'))
      if (getServerErrorStatus(error) === 409) {
        void queryClient.invalidateQueries({
          queryKey: ['model-orchestrations'],
        })
      }
    },
  })
  const remove = useMutation({
    mutationFn: async (id: number) => {
      const response = await api.delete(`/api/orchestrations/${id}`)
      requireServerSuccess(response.data)
    },
    onSuccess: async () => {
      await queryClient.invalidateQueries({
        queryKey: ['model-orchestrations'],
      })
      setDeleteTarget(null)
      toast.success(t('Model orchestration deleted'))
    },
    onError: (error) =>
      handleServerError(error, t('Failed to delete model orchestration')),
  })

  const executionFields = [
    { key: 'max_tool_rounds', label: t('Maximum tool rounds'), max: 16 },
    { key: 'max_tool_calls', label: t('Maximum tool calls'), max: 32 },
    { key: 'max_images', label: t('Maximum generated images'), max: 32 },
    {
      key: 'timeout_seconds',
      label: t('Execution timeout (seconds)'),
      max: 600,
    },
  ] as const
  const invalidLimits = executionFields.some((field) => {
    const value = form[field.key]
    return !Number.isInteger(value) || value < 1 || value > field.max
  })

  const update = <K extends keyof OrchestrationForm>(
    key: K,
    value: OrchestrationForm[K]
  ) => {
    setForm((current) => ({ ...current, [key]: value }))
  }

  return (
    <SettingsSection title={t('Model Orchestration')}>
      <Card>
        <CardHeader>
          <CardTitle>
            {form.id
              ? t('Edit orchestration model')
              : t('Create orchestration model')}
          </CardTitle>
        </CardHeader>
        <CardContent className='grid gap-4 md:grid-cols-2'>
          <p className='text-muted-foreground text-sm md:col-span-2'>
            {t(
              'Image orchestration supports Chat Completions with buffered SSE output.'
            )}{' '}
            {t(
              'Image editing accepts inline or public HTTPS PNG, JPEG, or WebP images from the latest user message.'
            )}{' '}
            {t(
              'Remote images are fetched with SSRF protection and a 20 MB size limit.'
            )}
          </p>
          <label className='grid gap-1'>
            <span>{t('Public model name')}</span>
            <Input
              value={form.public_model}
              onChange={(event) => update('public_model', event.target.value)}
            />
          </label>
          <label className='grid gap-1'>
            <span>{t('Primary model')}</span>
            <ComboboxInput
              aria-label={t('Primary model')}
              options={(modelsQuery.data ?? []).map((value) => ({
                value,
                label: value,
              }))}
              value={form.primary_model}
              onValueChange={(value) => update('primary_model', value)}
              disabled={modelsQuery.isPending || modelsQuery.isError}
            />
          </label>
          <label className='grid gap-1 md:col-span-2'>
            <span>{t('Description')}</span>
            <Textarea
              value={form.description}
              onChange={(event) => update('description', event.target.value)}
            />
          </label>
          <label className='flex items-center gap-2'>
            <Switch
              checked={form.enabled}
              onCheckedChange={(value) => update('enabled', value)}
            />
            <span>{t('Enable orchestration')}</span>
          </label>
          <label className='flex items-center gap-2'>
            <Switch
              checked={form.image_enabled}
              onCheckedChange={(value) =>
                setForm((current) => ({
                  ...current,
                  image_enabled: value,
                  image_edit_enabled: value && current.image_edit_enabled,
                }))
              }
            />
            <span>{t('Enable image generation tool')}</span>
          </label>
          <label className='flex items-center gap-2'>
            <Switch
              checked={form.image_edit_enabled}
              onCheckedChange={(value) => update('image_edit_enabled', value)}
              disabled={!form.image_enabled}
            />
            <span>{t('Enable image editing tool')}</span>
          </label>
          <label className='grid gap-1'>
            <span>{t('Image model')}</span>
            <ComboboxInput
              aria-label={t('Image model')}
              options={(modelsQuery.data ?? []).map((value) => ({
                value,
                label: value,
              }))}
              value={form.image_model}
              onValueChange={(value) => update('image_model', value)}
              disabled={modelsQuery.isPending || modelsQuery.isError}
            />
          </label>
          <label className='grid gap-1'>
            <span>{t('Image fallback models')}</span>
            <MultiSelect
              options={(modelsQuery.data ?? []).map((value) => ({
                value,
                label: value,
              }))}
              selected={form.image_fallback_models ?? []}
              onChange={(value) => update('image_fallback_models', value)}
              placeholder={t('Select fallback models')}
              disabled={modelsQuery.isPending || modelsQuery.isError}
            />
          </label>
          <label className='grid gap-1'>
            <span>{t('Allowed groups')}</span>
            <MultiSelect
              options={(groupsQuery.data ?? []).map((value) => ({
                value,
                label: value,
              }))}
              selected={form.allowed_groups ?? []}
              onChange={(value) => update('allowed_groups', value)}
              placeholder={t('Select groups')}
              disabled={groupsQuery.isPending || groupsQuery.isError}
            />
          </label>
          {executionFields.map((field) => (
            <label className='grid gap-1' key={field.key}>
              <span>{field.label}</span>
              <Input
                type='number'
                aria-label={field.label}
                aria-invalid={
                  !Number.isInteger(form[field.key]) ||
                  form[field.key] < 1 ||
                  form[field.key] > field.max
                }
                min={1}
                max={field.max}
                step={1}
                value={form[field.key] || ''}
                onChange={(event) =>
                  update(field.key, event.target.valueAsNumber || 0)
                }
              />
              <span className='text-muted-foreground text-xs'>
                1–{field.max}
              </span>
            </label>
          ))}
          {invalidLimits && (
            <p role='alert' className='text-destructive text-sm md:col-span-2'>
              {t(
                'Execution limits must be whole numbers within the displayed ranges.'
              )}
            </p>
          )}
          <div className='flex gap-2 md:col-span-2'>
            <Button
              type='button'
              disabled={save.isPending || invalidLimits}
              onClick={formMethods.handleSubmit((values) =>
                save.mutate(values)
              )}
            >
              {t('Save')}
            </Button>
            {form.id && (
              <Button
                type='button'
                variant='outline'
                onClick={() => setForm(emptyForm)}
              >
                {t('Cancel')}
              </Button>
            )}
          </div>
        </CardContent>
      </Card>
      {query.isPending && <LoadingState />}
      {query.isError && <ErrorState onRetry={() => void query.refetch()} />}
      {query.isSuccess && query.data.length === 0 && <EmptyState />}
      <div className='grid gap-3'>
        {(query.data ?? []).map((item) => (
          <Card key={item.id} size='sm'>
            <CardContent className='flex flex-wrap items-center justify-between gap-3'>
              <div>
                <div className='font-medium'>
                  {item.public_model} → {item.primary_model}
                </div>
                <div className='text-muted-foreground text-sm'>
                  {item.description || t('No description')}
                </div>
              </div>
              <div className='flex gap-2'>
                <Button
                  type='button'
                  variant='outline'
                  onClick={() =>
                    setForm({
                      ...emptyForm,
                      ...item,
                      max_tool_rounds: item.max_tool_rounds || 4,
                      max_tool_calls: item.max_tool_calls || 8,
                      max_images: item.max_images || 8,
                      timeout_seconds: item.timeout_seconds || 300,
                      allowed_groups: item.allowed_groups ?? [],
                      image_fallback_models: item.image_fallback_models ?? [],
                    })
                  }
                >
                  {t('Edit')}
                </Button>
                <Button
                  type='button'
                  variant='destructive'
                  disabled={remove.isPending}
                  onClick={() => setDeleteTarget(item)}
                >
                  {t('Delete')}
                </Button>
              </div>
            </CardContent>
          </Card>
        ))}
      </div>
      <ConfirmDialog
        open={deleteTarget !== null}
        onOpenChange={(open) => !open && setDeleteTarget(null)}
        title={t('Delete orchestration model')}
        desc={t('Delete this orchestration model?')}
        confirmText={t('Delete')}
        destructive
        handleConfirm={() => {
          if (deleteTarget) remove.mutate(deleteTarget.id)
        }}
        isLoading={remove.isPending}
      />
    </SettingsSection>
  )
}
