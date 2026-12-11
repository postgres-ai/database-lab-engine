import { useFormik } from 'formik'
import * as Yup from 'yup'

export type FormValues = {
  branch: string
  dataset: string
  cloneId: string
  snapshotId: string
  dbUser: string
  dbPassword: string
  protectionDurationMinutes: string
  subcloneCount: number
}

const Schema = Yup.object().shape({
  cloneId: Yup.string()
    .max(63, 'Clone ID cannot exceed 63 characters')
    .test(
      'valid-docker-name',
      'Clone ID must start with a letter or number and can only contain letters, numbers, underscores, periods, and hyphens',
      (value) => {
        if (!value) return true;
        // Docker container name requirements: start with letter/number, contain only ASCII [a-zA-Z0-9_.-]
        const validDockerName = /^[a-zA-Z0-9][a-zA-Z0-9_.-]*$/;
        return validDockerName.test(value);
      }
    ),
  snapshotId: Yup.string().required('Date state time is required'),
  dbUser: Yup.string().required('Database username is required'),
  dbPassword: Yup.string().required('Database password is required'),
  protectionDurationMinutes: Yup.string(),
  subcloneCount: Yup.number()
    .typeError('Subclone count must be a number between 0 and 64')
    .integer('Subclone count must be a whole number')
    .min(0, 'Subclone count must be between 0 and 64')
    .max(64, 'Subclone count must be between 0 and 64'),
})

export const useForm = (onSubmit: (values: FormValues) => void) => {
  const formik = useFormik<FormValues>({
    initialValues: {
      branch: '',
      dataset: '',
      cloneId: '',
      snapshotId: '',
      dbUser: '',
      dbPassword: '',
      protectionDurationMinutes: 'none',
      subcloneCount: 0,
    },
    validationSchema: Schema,
    onSubmit,
    validateOnBlur: false,
    validateOnChange: false,
  })

  return formik
}
