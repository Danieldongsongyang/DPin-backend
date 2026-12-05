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
import { useQuery } from '@tanstack/react-query'
import { useEffect, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'

import { ConfirmDialog } from '@/components/confirm-dialog'
import { Alert, AlertDescription } from '@/components/ui/alert'
import { Checkbox } from '@/components/ui/checkbox'
import { Label } from '@/components/ui/label'
import { getServerErrorMessage } from '@/lib/server-error-message'

import { getPlanPublication, publishPlan } from '../api'
import type { PlanMetadata } from '../types'

export function PlanPublicationDialog(props: {
  identity: string
  plan: PlanMetadata
  onClose: () => void
  onPublished: () => void
}) {
  const { t } = useTranslation()
  const [publishFilter, setPublishFilter] = useState(false)
  const [publishing, setPublishing] = useState(false)
  const [error, setError] = useState('')
  const active = useRef(true)
  const abort = useRef<AbortController | null>(null)
  useEffect(() => {
    active.current = true
    const controller = new AbortController()
    abort.current = controller
    return () => {
      active.current = false
      controller.abort()
    }
  }, [])
  const preview = useQuery({
    queryKey: [
      'bellobuddy-plan-publication',
      props.identity,
      props.plan.id,
      props.plan.version,
    ],
    queryFn: ({ signal }) => getPlanPublication(props.plan, signal),
    gcTime: 0,
    staleTime: Infinity,
    retry: false,
    refetchOnWindowFocus: false,
    refetchOnReconnect: false,
  })
  const failure =
    error || (preview.error ? getServerErrorMessage(preview.error) : '')
  return (
    <ConfirmDialog
      open
      onOpenChange={(open) => {
        if (!open && !publishing) props.onClose()
      }}
      title={t('Make plan public')}
      desc={t(
        'Publish a public copy of {{name}}? The original private plan and its job bindings stay unchanged. Enabled public copies can be selected by all users and are maintained by administrators.',
        { name: props.plan.name }
      )}
      confirmText={publishing ? t('Publishing...') : t('Make public')}
      isLoading={publishing}
      disabled={
        !preview.data ||
        !!failure ||
        (preview.data.requires_filter_publication && !publishFilter)
      }
      handleConfirm={async () => {
        if (
          !preview.data ||
          publishing ||
          failure ||
          (preview.data.requires_filter_publication && !publishFilter)
        ) {
          return
        }
        setPublishing(true)
        try {
          await publishPlan(preview.data, publishFilter, abort.current?.signal)
          if (active.current) props.onPublished()
        } catch (error) {
          if (active.current) setError(getServerErrorMessage(error))
        } finally {
          if (active.current) setPublishing(false)
        }
      }}
    >
      {preview.isPending && <p role='status'>{t('Loading...')}</p>}
      {preview.data?.linked_filter && (
        <p className='text-sm'>
          {t('Linked screening plan: {{name}}', {
            name: preview.data.linked_filter.name,
          })}
        </p>
      )}
      {preview.data?.requires_filter_publication && (
        <Label className='flex items-start gap-2'>
          <Checkbox
            checked={publishFilter}
            onCheckedChange={setPublishFilter}
            disabled={publishing}
          />
          {t('Also publish a public copy of the linked private screening plan')}
        </Label>
      )}
      {(props.plan.enabled === false ||
        preview.data?.linked_filter?.enabled === false) && (
        <p className='text-muted-foreground text-sm'>
          {t('Disabled plans remain disabled after becoming public.')}
        </p>
      )}
      {failure && (
        <Alert variant='destructive'>
          <AlertDescription>{failure}</AlertDescription>
        </Alert>
      )}
    </ConfirmDialog>
  )
}
