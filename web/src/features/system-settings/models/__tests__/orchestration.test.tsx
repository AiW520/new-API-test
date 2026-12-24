import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { toast } from 'sonner'
import { afterEach, expect, it, vi } from 'vitest'

import { api } from '@/lib/api'

import { OrchestrationSettings } from '../orchestration'

let client: QueryClient | undefined

afterEach(() => {
  client?.clear()
  vi.restoreAllMocks()
})

function renderSettings() {
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return render(
    <QueryClientProvider client={client}>
      <OrchestrationSettings />
    </QueryClientProvider>
  )
}

it('shows an empty state when no orchestration models exist', async () => {
  vi.spyOn(api, 'get').mockResolvedValue({ data: { success: true, data: [] } })
  renderSettings()
  expect(await screen.findByText('No Data')).toBeVisible()
})

it('shows an error and allows retry when loading orchestrations fails', async () => {
  const get = vi
    .spyOn(api, 'get')
    .mockResolvedValueOnce({
      data: { success: false, message: 'database unavailable' },
    })
    .mockResolvedValue({ data: { success: true, data: [] } })
  renderSettings()
  await userEvent.click(await screen.findByRole('button', { name: 'Retry' }))
  expect(await screen.findByText('No Data')).toBeVisible()
  expect(
    get.mock.calls.filter(([path]) => path === '/api/orchestrations')
  ).toHaveLength(2)
})

it('offers existing models and groups without allowing unconfigured values', async () => {
  vi.spyOn(api, 'get').mockImplementation(async (path) => {
    if (path === '/api/channel/models_enabled') {
      return { data: { success: true, data: ['text-main', 'image-main'] } }
    }
    if (path === '/api/group/') {
      return { data: { success: true, data: ['default', 'pro', 'auto'] } }
    }
    return { data: { success: true, data: [] } }
  })
  renderSettings()

  const primaryModel = await screen.findByRole('combobox', {
    name: 'Primary model',
  })
  await userEvent.click(primaryModel)
  expect(await screen.findByRole('option', { name: 'text-main' })).toBeVisible()
  expect(
    screen.queryByRole('option', { name: 'Other model' })
  ).not.toBeInTheDocument()

  const groupSelector = screen.getByRole('combobox', { name: 'Select groups' })
  await userEvent.click(groupSelector)
  await userEvent.click(await screen.findByRole('option', { name: 'pro' }))
  expect(screen.getByRole('option', { name: 'pro' })).toHaveAttribute(
    'aria-selected',
    'true'
  )
  expect(screen.queryByRole('option', { name: 'auto' })).not.toBeInTheDocument()
  await userEvent.keyboard('{Escape}')
  expect(screen.getByText('pro')).toBeVisible()
})

it('submits only selected image fallback models', async () => {
  const post = vi
    .spyOn(api, 'post')
    .mockResolvedValue({ data: { success: true } })
  vi.spyOn(api, 'get').mockImplementation(async (path) => {
    if (path === '/api/channel/models_enabled') {
      return {
        data: {
          success: true,
          data: ['text-main', 'image-main', 'image-backup'],
        },
      }
    }
    if (path === '/api/group/') {
      return { data: { success: true, data: ['default'] } }
    }
    return { data: { success: true, data: [] } }
  })
  renderSettings()

  await userEvent.click(
    await screen.findByRole('combobox', { name: 'Primary model' })
  )
  await userEvent.click(
    await screen.findByRole('option', { name: 'text-main' })
  )
  await userEvent.click(screen.getByRole('combobox', { name: 'Image model' }))
  await userEvent.click(
    await screen.findByRole('option', { name: 'image-main' })
  )
  const fallbackSelector = screen.getByRole('combobox', {
    name: 'Select fallback models',
  })
  await userEvent.click(fallbackSelector)
  await userEvent.click(
    await screen.findByRole('option', { name: 'image-backup' })
  )
  await userEvent.keyboard('{Escape}')
  const imageEditSwitch = screen.getByRole('switch', {
    name: 'Enable image editing tool',
  })
  expect(imageEditSwitch).toHaveAttribute('aria-disabled', 'true')
  await userEvent.click(
    screen.getByRole('switch', { name: 'Enable image generation tool' })
  )
  expect(imageEditSwitch).not.toHaveAttribute('aria-disabled', 'true')
  await userEvent.click(imageEditSwitch)
  await userEvent.type(
    screen.getByRole('textbox', { name: 'Public model name' }),
    'creative-auto'
  )
  await userEvent.click(screen.getByRole('button', { name: 'Save' }))

  await waitFor(() => expect(post).toHaveBeenCalled())
  expect(post.mock.calls[0][1]).toMatchObject({
    image_enabled: true,
    image_edit_enabled: true,
    image_fallback_models: ['image-backup'],
  })
})

it('keeps the model and dialog visible when deletion returns a business failure', async () => {
  vi.spyOn(api, 'get').mockImplementation(async (path) => ({
    data: {
      success: true,
      data:
        path === '/api/orchestrations'
          ? [
              {
                id: 1,
                public_model: 'creative-auto',
                primary_model: 'text-main',
                enabled: false,
                image_enabled: false,
              },
            ]
          : [],
    },
  }))
  vi.spyOn(api, 'delete').mockResolvedValue({
    data: { success: false, message: 'configuration changed' },
  })
  const error = vi.spyOn(toast, 'error').mockImplementation(() => 'error')
  const success = vi.spyOn(toast, 'success').mockImplementation(() => 'success')
  renderSettings()
  await screen.findByText(/creative-auto/)
  await userEvent.click(screen.getByRole('button', { name: 'Delete' }))
  const dialog = await screen.findByRole('alertdialog')
  await userEvent.click(within(dialog).getByRole('button', { name: 'Delete' }))
  await waitFor(() =>
    expect(error).toHaveBeenCalledWith('configuration changed')
  )
  expect(dialog).toBeVisible()
  expect(screen.getByText(/creative-auto/)).toBeVisible()
  expect(success).not.toHaveBeenCalled()
})

it('submits execution limits and blocks values outside the allowed range', async () => {
  vi.spyOn(api, 'get').mockResolvedValue({ data: { success: true, data: [] } })
  const post = vi
    .spyOn(api, 'post')
    .mockResolvedValue({ data: { success: true } })
  renderSettings()
  const calls = screen.getByRole('spinbutton', { name: 'Maximum tool calls' })
  await userEvent.clear(calls)
  await userEvent.type(calls, '33')
  expect(screen.getByRole('button', { name: 'Save' })).toBeDisabled()
  expect(screen.getByRole('alert')).toBeVisible()
  expect(post).not.toHaveBeenCalled()
  await userEvent.clear(calls)
  await userEvent.type(calls, '3')
  const timeout = screen.getByRole('spinbutton', {
    name: 'Execution timeout (seconds)',
  })
  await userEvent.clear(timeout)
  await userEvent.type(timeout, '60')
  await userEvent.click(screen.getByRole('button', { name: 'Save' }))
  await waitFor(() => expect(post).toHaveBeenCalled())
  expect(post.mock.calls[0][1]).toMatchObject({
    max_tool_rounds: 4,
    max_tool_calls: 3,
    max_images: 8,
    timeout_seconds: 60,
  })
})

it('turning image generation off clears and disables image editing', async () => {
  vi.spyOn(api, 'get').mockResolvedValue({ data: { success: true, data: [] } })
  const post = vi
    .spyOn(api, 'post')
    .mockResolvedValue({ data: { success: true } })
  renderSettings()
  const generate = screen.getByRole('switch', {
    name: 'Enable image generation tool',
  })
  const edit = screen.getByRole('switch', { name: 'Enable image editing tool' })
  await userEvent.click(generate)
  await userEvent.click(edit)
  expect(edit).toHaveAttribute('aria-checked', 'true')
  await userEvent.click(generate)
  expect(edit).toHaveAttribute('aria-disabled', 'true')
  expect(edit).toHaveAttribute('aria-checked', 'false')
  await userEvent.click(screen.getByRole('button', { name: 'Save' }))
  await waitFor(() => expect(post).toHaveBeenCalled())
  expect(post.mock.calls[0][1]).toMatchObject({
    image_enabled: false,
    image_edit_enabled: false,
  })
})

it('preserves the draft on a version conflict and loads the current version when editing again', async () => {
  const row = {
    id: 1,
    version: 4,
    public_model: 'creative-auto',
    primary_model: 'text-main',
    description: 'original description',
    enabled: false,
    image_enabled: false,
    image_edit_enabled: false,
  }
  vi.spyOn(api, 'get').mockImplementation(async (path) => ({
    data: {
      success: true,
      data: path === '/api/orchestrations' ? [{ ...row }] : [],
    },
  }))
  const conflictMessage =
    'Orchestration configuration changed. Reload it before saving.'
  const put = vi
    .spyOn(api, 'put')
    .mockImplementationOnce(async () => {
      row.version = 5
      row.description = 'another administrator saved this'
      throw {
        response: {
          status: 409,
          data: { success: false, message: conflictMessage },
        },
      }
    })
    .mockResolvedValue({ data: { success: true } })
  const error = vi.spyOn(toast, 'error').mockImplementation(() => 'error')
  const success = vi.spyOn(toast, 'success').mockImplementation(() => 'success')
  renderSettings()
  await userEvent.click(await screen.findByRole('button', { name: 'Edit' }))
  const description = screen.getByRole('textbox', { name: 'Description' })
  await userEvent.clear(description)
  await userEvent.type(description, 'unsaved draft')
  await userEvent.click(screen.getByRole('button', { name: 'Save' }))
  await waitFor(() => expect(error).toHaveBeenCalledWith(conflictMessage))
  expect(description).toHaveValue('unsaved draft')
  expect(success).not.toHaveBeenCalled()
  expect(put.mock.calls[0][1]).toMatchObject({
    version: 4,
    description: 'unsaved draft',
  })
  await screen.findByText('another administrator saved this')
  await userEvent.click(screen.getByRole('button', { name: 'Edit' }))
  expect(description).toHaveValue('another administrator saved this')
  await userEvent.click(screen.getByRole('button', { name: 'Save' }))
  await waitFor(() => expect(put).toHaveBeenCalledTimes(2))
  expect(put.mock.calls[1][1]).toMatchObject({ version: 5 })
})
